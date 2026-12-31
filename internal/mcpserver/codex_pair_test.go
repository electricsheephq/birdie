//go:build darwin || linux

package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestCodexWaitsForOneTurnAndRespectsEsc(t *testing.T) {
	now := time.Now()
	p := codexPair{started: now, wait: pairWait{since: now}}
	turn := codexTurn{ID: "first", Status: "interrupted", StartedAt: now.Unix() - 5}
	if p.busy(turn, now) {
		t.Fatal("crashed previous process")
	}
	turn.StartedAt = now.Unix() - 1
	for _, delay := range []time.Duration{5, 15, 30, 60, 60} {
		if !p.busy(turn, now) || p.wait.next.Sub(now) != delay*time.Second {
			t.Fatal("did not back off")
		}
	}
	turn.ID = "second"
	if p.busy(turn, now) {
		t.Fatal("user's next prompt starved mail")
	}
	end := now.Unix()
	turn.CompletedAt = &end
	if !p.busy(turn, now) {
		t.Fatal("queued after escape")
	}
	beforeRestart := turn
	beforeRestart.StartedAt = p.started.Unix() - 10
	if p.busy(beforeRestart, now) {
		t.Error("shutdown from an earlier bridge held mail")
	}
	// Escape can end the very turn that busy() was already tracking.
	p.wait.turn = turn.ID
	if !p.busy(turn, now) {
		t.Fatal("ignored escape during a tracked turn")
	}
	turn.ID, turn.CompletedAt = "resumed", nil
	if !p.busy(turn, now) || p.wait.turn != turn.ID {
		t.Error("queued during the first turn after escape")
	}
	turn.Status = "completed"
	if p.busy(turn, now) || p.busy(codexTurn{}, now) {
		t.Fatal("lost wake on completion or unknown status")
	}
}

func TestCodexPairIsOptInAndScoped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	t.Setenv("BIRDIE_CODEX_PAIR", "")
	if DetectHost("codex", HostOptions{}).(*codexHost).pair != nil {
		t.Fatal("default changed")
	}
	t.Setenv("BIRDIE_CODEX_PAIR", "second")
	for _, o := range []HostOptions{{NoPush: true}, {ServerName: "third"}} {
		if DetectHost("codex", o).(*codexHost).pair != nil {
			t.Fatal("unexpected group")
		}
	}
	a := newCodexPair("", "second")
	b := newCodexPair("second", "second")
	if a.notice() != b.notice() || a.side == b.side || a.dir != b.dir {
		t.Fatal("unstable pair")
	}
	f, _, err := a.open("same")
	if err != nil || f == nil {
		t.Fatal(err)
	}
	defer f.Close()
	if g, _, err := b.open("same"); err != nil || g != nil {
		t.Fatal("contending writer")
	}
	g, _, err := b.open("different")
	if g == nil || err != nil {
		t.Fatal("unrelated session blocked")
	}
	g.Close()
	f.Close()
	g, _, err = b.open("same")
	if g == nil || err != nil {
		t.Fatal("lock not released")
	}
	g.Close()
	if (pairHint{Since: 1, Seen: time.Now().Add(-11 * time.Second).UnixNano()}).fresh(time.Now()) {
		t.Fatal("stale")
	}
}

func TestCodexEarlyReadCancelsOnlyItsOwnPendingWake(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("CODEX_THREAD_ID", "s1")
	t.Setenv("BIRDIE_CODEX_PAIR", "second")
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	const cli = `#!/bin/sh
if [ "$1" = queue ]; then
  printf '%s\n' "$5" >> frames
  exit 0
fi
[ "$1" = app-server ] || exit 1
IFS= read -r line
echo '{"id":1,"result":{}}'
IFS= read -r ready
IFS= read -r list
case "$list" in *'"itemsView":"notLoaded"'*'"limit":1'*'"threadId":"s1"'*) ;; *) exit 1;; esac
status=completed
[ -f busy ] && status=inProgress
printf '{"id":20,"result":{"data":[{"id":"a","status":"%s","startedAt":%s}]}}\n' "$status" 2500000000
IFS= read -r list
echo '{"id":2,"result":{"data":[]}}'
`
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	for _, early := range []bool{true, false} {
		var servers [2]*Server
		var hosts [2]*codexHost
		var checks []func()
		ctx := t.Context()
		for i, name := range []string{"birdie", "second"} {
			s, st, m, _ := bridge(t)
			h := DetectHost("codex", HostOptions{ServerName: name}).(*codexHost)
			h.fallback.Cwd = dir
			s.host = h
			s.syncSession(ctx, h)
			servers[i], hosts[i] = s, h
			checks = append(checks, func() {
				if status(t, st, m.ID) != bus.StatusDelivered {
					t.Fatal("mail was not delivered")
				}
			})
		}
		poll := func(i int) {
			s, h := servers[i], hosts[i]
			h.pair.wait.next = time.Time{}
			if !s.pairReminder(ctx, h, "s1", s.convNow()) {
				t.Fatal("unexpected fallback")
			}
		}
		busy := filepath.Join(dir, "busy")
		frames := filepath.Join(dir, "frames")
		// Neither side has advertised yet. If the lock outlives the
		// coalescing interval, the first writer must still let its peer
		// publish before deciding which inboxes to include.
		lock, _, err := hosts[0].pair.open("s1")
		if err != nil || lock == nil {
			t.Fatal("missing test lock", err)
		}
		poll(0)
		poll(1)
		lock.Close()
		poll(0)
		poll(1)
		if _, err := os.Stat(frames); !os.IsNotExist(err) {
			t.Fatal("queued separate reminders on lock recovery")
		}
		if err := os.WriteFile(busy, nil, 0600); err != nil {
			t.Fatal(err)
		}
		poll(0)
		poll(1)
		poll(0)
		poll(1)
		if _, err := os.Stat(frames); !os.IsNotExist(err) {
			t.Fatal("reminded during busy turn")
		}
		if early {
			servers[0].handle(ctx, checkInbox)
		}
		if err := os.Remove(busy); err != nil {
			t.Fatal(err)
		}
		poll(1)
		if !early {
			// Simulate immediate dispatch. There is nothing left in the CLI
			// queue when the other pump checks, yet there must be no second turn.
			poll(0)
			servers[0].handle(ctx, checkInbox)
		}
		servers[1].handle(ctx, checkInbox)
		for _, check := range checks {
			check()
		}
		want := hosts[1].pair.notice()
		if early {
			want = hosts[1].notice() + latePeer
		}
		got, err := os.ReadFile(frames)
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Fatalf("wanted %q once, got %q (%v)", want, got, err)
		}
		if err := os.Remove(frames); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPairedLateArrival(t *testing.T) {
	for _, skipped := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CACHE_HOME", dir)
			t.Setenv("PATH", dir)
			t.Setenv("CODEX_THREAD_ID", "s1")
			t.Setenv("BIRDIE_CODEX_PAIR", "second")
			t.Setenv("BIRDIE_CODEX_DELIVERY", "")
			names := [2]string{"birdie", "second"}
			if reverse {
				names[0], names[1] = names[1], names[0]
			}
			ctx := t.Context()
			a, _, _, out := bridge(t)
			b, st, m, _ := bridge(t)
			makeHost := func(s *Server, name string) *codexHost {
				h := DetectHost("codex", HostOptions{ServerName: name}).(*codexHost)
				h.fallback.Cwd = dir
				s.host = h
				s.syncSession(ctx, h)
				return h
			}
			ha, hb := makeHost(a, names[0]), makeHost(b, names[1])
			const cli = `#!/bin/sh
if [ "$1" = queue ]; then echo "$5" >>frames; exit 0; fi
read a
echo '{"id":1,"result":{}}'
read a
read a
case "$a" in
 *thread/turns/list*) echo '{"id":20,"result":{"data":[]}}'; read a ;;
esac
if [ -f frames ]; then
 IFS= read -r msg <frames
 printf '{"id":2,"result":{"data":[{"input":[{"type":"text","text":"%s"}]}]}}\n' "$msg"
else
 echo '{"id":2,"result":{"data":[]}}'
fi
`
			if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(cli), 0700); err != nil {
				t.Fatal(err)
			}
			poll := func(s *Server, h *codexHost) {
				h.pair.wait.next = time.Time{}
				if !s.pairReminder(ctx, h, "s1", s.convNow()) {
					t.Fatal("pair fallback")
				}
			}
			poll(a, ha)
			poll(a, ha)
			// Simulate a retry with the longer notice still queued, both
			// with pairing enabled and after falling back to one inbox.
			poll(a, ha)
			poll(a, ha)
			if !a.inspectQueue(ctx, ha, "s1", nil, false, "").own {
				t.Error("single-inbox fallback missed its paired reminder")
			}
			poll(b, hb)
			poll(b, hb)
			frames := filepath.Join(dir, "frames")
			got, err := os.ReadFile(frames)
			if err != nil || strings.Count(string(got), "\n") != 1 {
				t.Errorf("expected one reminder, got %q", got)
			}
			a.handle(ctx, checkInbox)
			if !strings.Contains(out.String(), "also_check_inbox") || !strings.Contains(out.String(), names[1]+".check_inbox") {
				t.Error("missing late peer direction")
			}
			if status(t, st, m.ID) == bus.StatusDelivered {
				t.Fatal("peer consumed by wrong bridge")
			}
			if skipped && reverse {
				// Even a stuck peer prompt must not suppress mail forever.
				hb.pair.wait.since = time.Now().Add(-time.Hour)
				poll(b, hb)
				got, err := os.ReadFile(frames)
				if err != nil || string(got) != ha.notice()+latePeer+"\n"+hb.notice()+latePeer+"\n" {
					t.Error("hour fallback did not wake the second inbox")
				}
			}
			if err := os.Remove(frames); err != nil {
				t.Fatal(err)
			}
			if skipped && !reverse {
				// The peer did not follow the hint. Its prompt has left the queue.
				poll(b, hb)
				if got, err := os.ReadFile(frames); err != nil || strings.TrimSpace(string(got)) != hb.notice()+latePeer {
					t.Fatal("lost fallback for skipped inbox")
				}
			}
			b.handle(ctx, checkInbox)
			if ha.pair.duePeer("s1") != "" {
				t.Fatal("stale hint after read")
			}
			if status(t, st, m.ID) != bus.StatusDelivered {
				t.Fatal("missing late mail")
			}
			if hb.pair.wait.session != "" {
				t.Fatal("obsolete wait retained")
			}
		}
	}
}

// The store temporarily withholds even the old mail while a new arrival
// settles. The busy turn must still reach its original one-hour limit.
func TestNewMailDoesNotRestartTheBusyTurnWait(t *testing.T) {
	t.Setenv("BIRDIE_CODEX_PAIR", "second")
	c := newCodexChat(t, HostOptions{ServerName: "birdie"})
	c.stub(`#!/bin/sh
if [ "$1" = app-server ]; then
  IFS= read -r init
  echo '{"id":1,"result":{}}'
  IFS= read -r ready
  IFS= read -r list
  echo '{"id":20,"result":{"data":[{"id":"first","status":"inProgress","startedAt":2500000000}]}}'
  IFS= read -r list
  echo '{"id":2,"result":{"data":[]}}'
  exit 0
fi
[ "$1 $2 $3 $4" = "queue --thread desk --message" ] || exit 2
printf '%s\0' "$5" >> frames
`)
	first := c.send("p1", "one")
	c.poll()
	w := &c.h.pair.wait
	w.next = time.Time{}
	c.poll()
	if w.turn != "first" || len(c.frames()) != 0 {
		t.Fatal("expected a busy turn without a reminder")
	}
	w.since = time.Now().Add(-61 * time.Minute)
	second, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: "two", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	c.poll()
	if w.session != "" || len(c.frames()) != 0 {
		t.Fatal("empty claim left a visible wait or sent a reminder")
	}
	c.advance(bus.Coalesce + time.Second)
	c.poll()
	c.poll()
	if frames := c.frames(); len(frames) != 1 || frames[0] != c.h.notice()+latePeer {
		t.Fatalf("want one reminder after original timeout, got %q", frames)
	}
	text, failed := c.call(c.s, readInbox)
	if failed || !strings.Contains(text, first.ID) || !strings.Contains(text, second.ID) {
		t.Fatal("missing mail after settling")
	}
	c.want(first, bus.StatusDelivered)
	c.want(second, bus.StatusDelivered)
	c.poll()
	if len(c.frames()) != 1 {
		t.Fatal("another reminder after reading")
	}
}

func TestOnlyTheSameUnreadBatchResumesAcrossAShortGap(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"same", "new", "read", "other", "conversation", "expired"} {
		t.Run(mode, func(t *testing.T) {
			p := codexPair{dir: t.TempDir(), wait: pairWait{session: "s", conv: 5, turn: "turn", anchor: "a", since: now.Add(-time.Hour)}}
			p.suspend("s", now)
			if p.wait.session != "" {
				t.Fatal("empty poll kept a due hint")
			}
			id, session, conv, at := "a", "s", uint64(5), now.Add(time.Second)
			switch mode {
			case "new":
				id = "b"
			case "read":
				p.clear("s")
			case "other":
				session = "z"
			case "conversation":
				conv++
			case "expired":
				at = now.Add(time.Minute)
			}
			p.resume(session, conv, id, at)
			if (p.wait.session != "") != (mode == "same") {
				t.Fatal("wrong carryover")
			}
			if mode == "same" && (p.wait.next.After(at) || p.wait.since != at || p.busy(codexTurn{ID: "turn", Status: "inProgress", StartedAt: now.Unix()}, at)) {
				t.Fatal("lost elapsed time or reused coverage")
			}
		})
	}
}

// During settling, an urgent count alone cannot tell us which message
// survived. It also leaves out a digest whose wait is already over.
func TestOnlyMailStillDueKeepsItsTurn(t *testing.T) {
	for _, tc := range []struct {
		name, priority string
		keep           bool
	}{
		{"ordinary", "p1", true},
		{"due digest", "p3", true},
		{"read elsewhere", "p1", false},
		{"pull only", "p1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BIRDIE_CODEX_PAIR", "second")
			c := newCodexChat(t, HostOptions{})
			first := c.send(tc.priority, "one")
			if tc.priority == "p3" {
				c.advance(bus.DigestEvery)
			}
			c.poll()
			w := &c.h.pair.wait
			if w.session != "desk" {
				t.Fatal("no initial wait")
			}
			w.turn = "old"
			if tc.name == "read elsewhere" {
				got, err := c.s.c.Inbox(t.Context(), "", 0)
				if err != nil || len(got) != 1 || got[0].ID != first.ID {
					t.Fatal("expected first message", err)
				}
				if err := c.s.c.Ack(t.Context(), first.ID, got[0].LeaseUntil); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: "two", Priority: tc.priority}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "pull only" {
				c.s.pullOnly.Store(true)
				if _, err := c.s.notifyCodex(t.Context(), c.h, "desk", c.s.convNow()); err != nil {
					t.Fatal(err)
				}
			} else {
				c.poll()
				c.advance(bus.Coalesce + time.Second)
				c.poll()
			}
			if (w.turn == "old") != tc.keep || len(c.frames()) != 0 {
				t.Fatalf("turn %q, frames %q", w.turn, c.frames())
			}
		})
	}
}

// The message that waited longest isn't always the first of the next batch.
func TestAWaitResumesWhenItsMessageIsStillThereButNotFirst(t *testing.T) {
	t.Setenv("BIRDIE_CODEX_PAIR", "second")
	c := newCodexChat(t, HostOptions{})
	c.listing()
	c.send("p1", "one")
	old := c.send("p1", "two")
	c.poll()
	w := &c.h.pair.wait
	since := time.Now().Add(-50 * time.Minute)
	w.since, w.anchor = since, old.ID
	if _, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: "three", Priority: "p1"}); err != nil {
		t.Fatal(err)
	}
	c.poll()
	if w.session != "" {
		t.Fatal("new mail didn't hold up the rest")
	}
	c.advance(bus.Coalesce + time.Second)
	c.poll()
	if !w.start().Equal(since) {
		t.Fatalf("started again at %v, want %v", w.start(), since)
	}
}
