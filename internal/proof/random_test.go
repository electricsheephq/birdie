//go:build proof

package main

// Random sequences against the real bus and store: sends, claims, showing,
// confirming, dying bridges, sessions that come and go, hours passing, and a
// daemon that can die just before or after any write. The bridge is a small
// model here (the rig in main.go runs the real one). rapid cuts a failing
// sequence down to its shortest form.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"birdie/internal/bus"
	"birdie/internal/store"
)

// died is the panic that stands for the daemon being killed.
type died struct{}

// mortal is the real store under a daemon that can die around a write.
type mortal struct {
	bus.Store
	left  int // writes until it dies; negative for never
	after bool
	swept func()
}

func (s *mortal) write(f func() error) error {
	if s.left < 0 {
		return f()
	}
	if s.left--; s.left >= 0 {
		return f()
	}
	if s.after {
		f()
	}
	panic(died{})
}

func (s *mortal) InsertMessage(ctx context.Context, m bus.Message) error {
	return s.write(func() error { return s.Store.InsertMessage(ctx, m) })
}
func (s *mortal) ClaimInbox(ctx context.Context, f bus.ClaimFilter, now time.Time) (out []bus.Message, d time.Duration, err error) {
	err = s.write(func() error { out, d, err = s.Store.ClaimInbox(ctx, f, now); return err })
	return out, d, err
}
func (s *mortal) Settle(ctx context.Context, id, agent string, ok bool, at time.Time, lease int64) (out []string, err error) {
	err = s.write(func() error { out, err = s.Store.Settle(ctx, id, agent, ok, at, lease); return err })
	return out, err
}
func (s *mortal) MarkReplied(ctx context.Context, id, agent, session string, same bool) (ok bool, err error) {
	err = s.write(func() error { ok, err = s.Store.MarkReplied(ctx, id, agent, session, same); return err })
	return ok, err
}
func (s *mortal) UpsertSession(ctx context.Context, v bus.Session) error {
	return s.write(func() error { return s.Store.UpsertSession(ctx, v) })
}
func (s *mortal) MoveSession(ctx context.Context, agent, from, to string) error {
	return s.write(func() error { return s.Store.MoveSession(ctx, agent, from, to) })
}
func (s *mortal) EndSession(ctx context.Context, agent, id string, at time.Time) error {
	return s.write(func() error { return s.Store.EndSession(ctx, agent, id, at) })
}
func (s *mortal) SettleHeld(ctx context.Context, q bus.HoldQuery, build func([]bus.HeldMessage) []bus.Message) (h []bus.HeldMessage, m []bus.Message, err error) {
	err = s.write(func() error { h, m, err = s.Store.SettleHeld(ctx, q, build); return err })
	if !q.Expire && q.Lapsed && len(h) < q.Limit && s.swept != nil {
		s.swept() // the sweep's last step
	}
	return h, m, err
}

type sent struct {
	content, from, to, id string
	refused               bool
	excused               bool // a bridge died between showing and confirming it
}

// talk is one conversation and the bridge that serves it.
type talk struct {
	screen   []string // contents shown, in order; it outlives the bridge
	claimed  []bus.Message
	unsaid   []bus.Message // shown, not yet confirmed
	seen     map[string]bool
	gone     bool
	reported bool
}

type model struct {
	t     *rapid.T
	st    *store.SQLite
	db    *sql.DB
	mort  *mortal
	b     *bus.Bus
	talks map[string]*talk
	sent  []*sent
	hide  string // a planted bug, or ""
}

var names = []string{"s0", "s1", "s2"}

func (m *model) boot() {
	m.mort = &mortal{Store: m.st, left: -1}
	m.b = m.newBus()
}

func (m *model) newBus() *bus.Bus {
	b := bus.New(m.mort, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.LoopLimit, b.HoldFor, b.QuietFor = -1, 30*time.Minute, -1
	return b
}

// try runs one call to the daemon. If the daemon dies in it, a new one starts
// on the same database and the caller gets no answer.
func (m *model) try(f func(ctx context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(died); !ok {
				panic(r)
			}
			m.boot()
			err = fmt.Errorf("the daemon died")
		}
	}()
	return f(context.Background())
}

func (m *model) report(name string) {
	if m.try(func(ctx context.Context) error {
		return m.b.ReportSession(ctx, "claude", name, bus.SessionInput{Name: name, Tier: bus.TierPush, State: bus.StateIdle, ActiveAt: time.Now()})
	}) == nil {
		m.talks[name].reported = true
	}
}

func (m *model) send(from, to, priority, kind, reply string) {
	s := &sent{content: fmt.Sprintf("tok:%d:", len(m.sent)), from: from, to: to}
	m.sent = append(m.sent, s)
	in := bus.SendInput{To: "claude/" + to, FromSession: from, Content: s.content, Priority: priority, Kind: kind, InReplyTo: reply}
	if err := m.try(func(ctx context.Context) error {
		got, err := m.b.Send(ctx, "claude", in)
		s.id = got.ID
		return err
	}); err != nil {
		s.refused = m.hide != "silence"
	}
}

func (m *model) claim(name, at string) {
	c := m.talks[name]
	m.try(func(ctx context.Context) error {
		got, err := m.b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: name, Push: true, At: at, Triage: true, Lease: 2 * time.Minute})
		if err != nil {
			return err
		}
		c.claimed = append(c.claimed, got...)
		return nil
	})
}

func (m *model) show(name string) {
	c := m.talks[name]
	if len(c.claimed) == 0 {
		return
	}
	next := c.claimed[0]
	c.claimed = c.claimed[1:]
	if !c.seen[next.ID] {
		c.screen = append(c.screen, next.ID+" from "+next.From+" "+next.Content)
		c.seen[next.ID] = m.hide != "repeat"
	}
	c.unsaid = append(c.unsaid, next)
}

func (m *model) confirm(name string) {
	c := m.talks[name]
	if len(c.unsaid) == 0 {
		return
	}
	next := c.unsaid[0]
	c.unsaid = c.unsaid[1:]
	m.try(func(ctx context.Context) error { return m.b.Ack(ctx, "claude", next.ID, next.LeaseUntil) })
}

func (m *model) giveBack(name string) {
	c := m.talks[name]
	if len(c.claimed) == 0 {
		return
	}
	next := c.claimed[0]
	c.claimed = c.claimed[1:]
	m.try(func(ctx context.Context) error {
		if m.hide == "loss" {
			return m.b.Ack(ctx, "claude", next.ID, next.LeaseUntil)
		}
		return m.b.Nack(ctx, "claude", next.ID, next.LeaseUntil)
	})
}

func (m *model) killBridge(name string) {
	c := m.talks[name]
	// Anything shown whose confirmation the daemon doesn't have can come again.
	for _, s := range m.sent {
		if s.to == name && s.id != "" && c.seen[s.id] && !m.settled(s.id) {
			s.excused = true
		}
	}
	c.claimed, c.unsaid, c.seen = nil, nil, map[string]bool{}
}

func (m *model) status(id string) (status, lead string) {
	must(m.db.QueryRow(`SELECT status, folded_into FROM messages WHERE id = ?`, id).Scan(&status, &lead))
	return
}

func (m *model) settled(id string) bool {
	s, _ := m.status(id)
	return s == bus.StatusDelivered || s == bus.StatusReplied || s == bus.StatusExpired
}

// pass lets time pass, by moving every time there is back.
func (m *model) pass(d time.Duration) {
	ms := d.Milliseconds()
	for _, q := range []string{
		`UPDATE messages SET created_at = created_at - ?`,
		`UPDATE messages SET held_at = held_at - ? WHERE held_at > 0`,
		`UPDATE messages SET lease_until = lease_until - ? WHERE lease_until > 0`,
		`UPDATE inbox_releases SET released_at = released_at - ?`,
		`UPDATE sessions SET active_at = active_at - ?, last_seen = last_seen - ` + fmt.Sprint(ms),
		`UPDATE sessions SET ended_at = ended_at - ? WHERE ended_at > 0`,
	} {
		_, err := m.db.Exec(q, ms)
		must(err)
	}
	for _, c := range m.talks {
		for _, l := range [][]bus.Message{c.claimed, c.unsaid} {
			for i := range l {
				l[i].LeaseUntil -= ms
			}
		}
	}
}

func (m *model) sweep() {
	m.try(func(context.Context) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.mort.swept = cancel
		// A bus sweeps once a real minute, so each sweep here gets a fresh one.
		m.newBus().RunDelivery(ctx)
		if ctx.Err() == context.DeadlineExceeded {
			m.t.Fatal("the sweep never finished")
		}
		return nil
	})
	m.mort.swept = nil
}

// calm ends the trouble: everyone who is still there takes what is left.
func (m *model) calm() {
	m.mort.left = -1
	for round := 0; round < 12; round++ {
		for _, n := range names {
			if c := m.talks[n]; !c.gone {
				m.report(n)
				m.claim(n, bus.Boundary)
				for len(c.claimed) > 0 {
					m.show(n)
				}
				for len(c.unsaid) > 0 {
					m.confirm(n)
				}
			}
		}
		var open int
		must(m.db.QueryRow(`SELECT COUNT(*) FROM messages m WHERE status IN ('queued','claimed')`).Scan(&open))
		if open == 0 {
			return
		}
		m.pass(time.Hour)
		for _, n := range names {
			if !m.talks[n].gone {
				m.report(n)
			}
		}
		m.sweep()
	}
}

func (m *model) judge() {
	for _, s := range m.sent {
		if s.refused {
			continue // told at once, whether or not it arrived (a known break)
		}
		times := 0
		for _, line := range m.talks[s.to].screen {
			if strings.HasSuffix(line, s.content) || strings.Contains(line, s.content+"\n") {
				times++
			}
		}
		if times > 1 && !s.excused {
			m.t.Fatalf("%s was shown %d times, and no bridge died holding it", s.content, times)
		}
		if times > 0 || m.talks[s.from].gone {
			continue
		}
		status, lead := "never saved", ""
		if s.id != "" {
			status, lead = m.status(s.id)
		}
		if lead != "" {
			continue // a newer update on its thread stands for it, and says so
		}
		if !slices.ContainsFunc(m.talks[s.from].screen, func(l string) bool {
			return strings.Contains(l, "from "+bus.SystemSender+" ") && strings.Contains(l, s.id) && strings.Contains(l, " expired. ")
		}) || s.id == "" {
			m.t.Fatalf("%s from %s to %s was lost in silence (status %s)", s.content, s.from, s.to, status)
		}
	}
}

func explore(t *rapid.T, hide string) {
	dir, err := os.MkdirTemp("", "bp")
	must(err)
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "bus.db")
	m := &model{t: t, talks: map[string]*talk{}, hide: hide}
	m.st, err = store.Open(path)
	must(err)
	defer m.st.Close()
	m.db, err = sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	must(err)
	defer m.db.Close()
	must(m.st.CreateAgent(context.Background(), bus.Agent{Name: "claude", TokenHash: "x", Delivery: bus.DeliveryPull, CreatedAt: time.Now(),
		Config: map[string]string{"triage": rapid.SampledFrom([]string{"on", "off"}).Draw(t, "triage")}}))
	m.boot()
	for _, n := range names {
		m.talks[n] = &talk{seen: map[string]bool{}}
		m.report(n)
	}
	name := rapid.SampledFrom(names)
	here := func(t *rapid.T) string {
		n := name.Draw(t, "conversation")
		if m.talks[n].gone {
			t.Skip("it is gone")
		}
		return n
	}
	t.Repeat(map[string]func(*rapid.T){
		"send": func(t *rapid.T) {
			from, to := here(t), name.Draw(t, "to")
			m.send(from, to, rapid.SampledFrom([]string{"p0", "p1", "p3"}).Draw(t, "priority"), rapid.SampledFrom([]string{"result", "status", "question"}).Draw(t, "kind"), "")
		},
		"follow up": func(t *rapid.T) {
			var ok []*sent
			for _, s := range m.sent {
				// Following up on a message to itself that it hasn't read marks
				// that message answered, unseen: TestANoteToSelf shows it.
				if s.id != "" && !m.talks[s.from].gone && s.from != s.to {
					ok = append(ok, s)
				}
			}
			if len(ok) == 0 {
				t.Skip("nothing to follow up")
			}
			s := rapid.SampledFrom(ok).Draw(t, "after")
			m.send(s.from, s.to, rapid.SampledFrom([]string{"p1", "p3"}).Draw(t, "priority"), "status", s.id)
		},
		"claim": func(t *rapid.T) {
			m.claim(here(t), rapid.SampledFrom([]string{bus.Boundary, bus.Midturn, ""}).Draw(t, "at"))
		},
		"show":        func(t *rapid.T) { m.show(here(t)) },
		"confirm":     func(t *rapid.T) { m.confirm(here(t)) },
		"give back":   func(t *rapid.T) { m.giveBack(here(t)) },
		"kill bridge": func(t *rapid.T) { m.killBridge(here(t)) },
		"report":      func(t *rapid.T) { m.report(here(t)) },
		"close": func(t *rapid.T) {
			n := here(t)
			m.try(func(ctx context.Context) error { return m.b.EndSession(ctx, "claude", n) })
		},
		"gone for good": func(t *rapid.T) {
			n := here(t)
			m.killBridge(n)
			m.talks[n].gone = true
		},
		"time": func(t *rapid.T) {
			m.pass(rapid.SampledFrom([]time.Duration{5 * time.Second, 3 * time.Minute, time.Hour}).Draw(t, "passes"))
		},
		"sweep": func(*rapid.T) { m.sweep() },
		"arm": func(t *rapid.T) {
			m.mort.left, m.mort.after = rapid.IntRange(0, 4).Draw(t, "writes until it dies"), rapid.Bool().Draw(t, "after the write")
		},
	})
	m.calm()
	m.judge()
}

// PLANT=loss, repeat or silence puts a bug in the model bridge or sender, so
// that a run which should fail can be seen to.
func TestNoSequenceLosesOrRepeatsAMessage(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { explore(t, os.Getenv("PLANT")) })
}
