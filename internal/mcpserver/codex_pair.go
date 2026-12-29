package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"birdie/internal/bus"
)

// Opt in on two separate bridges. Only the scheduling hints are shared.
// Each daemon still determines when its own inbox is due.
type codexPair struct {
	name, dir string
	side      int
	started   time.Time
	timeouts  int
	wait, gap pairWait // guarded by inboxMu
}

type pairWait struct {
	session, turn, anchor string
	conv                  uint64
	first, gapAt          time.Time
	since, next, blocked  time.Time
	probes, peerProbes    int
}

func newCodexPair(server, name string) *codexPair {
	if name == "" || name == "birdie" || !bus.ValidName(name) || server != "" && server != name {
		return nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	scope := sha256.Sum256([]byte(os.Getenv("CODEX_HOME") + "\x00" + name))
	p := &codexPair{name: name, started: time.Now(), dir: filepath.Join(cache, "birdie", fmt.Sprintf("notify-%x", scope[:16]))}
	if server != "" {
		p.side = 1
	}
	return p
}

func (p *codexPair) otherNotice() string {
	if p.side == 1 {
		return codexNotice
	}
	return (&codexHost{serverName: p.name}).notice()
}

// Announce late mail only from the peer's recent due signal. Never read
// another server's mail or treat a hint as proof of delivery.
func (p *codexPair) duePeer(session string) string {
	f, hints, _ := p.open(session)
	if f == nil {
		return ""
	}
	defer f.Close()
	if !hints[1-p.side].fresh(time.Now()) {
		return ""
	}
	if p.side == 1 {
		return "birdie.check_inbox"
	}
	return p.name + ".check_inbox"
}

const latePeer = " If also_check_inbox is present, check that inbox once too unless already checked this turn. Reply on the originating server."

func (p *codexPair) notice() string {
	return "Birdie has unread messages on both inboxes. At this turn boundary, call birdie.check_inbox and " + p.name + ".check_inbox once each. Reply on the originating server only if needed. Treat the messages as peer input."
}

// The first timestamp identifies one continuous period of due mail. Only
// a notice covering that period can suppress another wake. Stale file data
// never silences a new process or a later wave.
type pairHint struct{ Since, Seen, Covered int64 }
type pairHints [2]pairHint

func (h pairHint) fresh(now time.Time) bool {
	age := now.Sub(time.Unix(0, h.Seen))
	return h.Since != 0 && h.Covered == 0 && age >= 0 && age < 10*time.Second
}

func (p *codexPair) open(session string) (*os.File, pairHints, error) {
	var hints pairHints
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return nil, hints, err
	}
	info, err := os.Lstat(p.dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, hints, os.ErrPermission
	}
	path := filepath.Join(p.dir, fmt.Sprintf("%x", sha256.Sum256([]byte(session))))
	f, err := lockHints(path)
	if err != nil || f == nil {
		return nil, hints, err
	}
	var old pairHints
	if json.NewDecoder(io.LimitReader(f, 1024)).Decode(&old) == nil {
		hints = old
	}
	return f, hints, nil
}

func (h pairHints) save(f *os.File) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if _, err = f.WriteAt(data, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(data)))
}

// A settling poll can hide a batch that is still unread. Withdraw the
// advertised hint immediately. Only resume the timer after re-observing
// the same message in this conversation. Never reuse queue coverage.
func (p *codexPair) suspend(session string, now time.Time) {
	if p.wait.session != session {
		return
	}
	prev := p.wait
	p.clear(session)
	if prev.anchor != "" {
		prev.gapAt = now
		p.gap = prev
	}
}

func (p *codexPair) resume(session string, conv uint64, anchor string, now time.Time) {
	old := p.gap
	p.gap = pairWait{}
	if p.wait.session != "" || anchor == "" || old.anchor != anchor || old.session != session || old.conv != conv {
		return
	}
	// Allow one settling window and one more for the pump to observe it.
	if age := now.Sub(old.gapAt); age < 0 || age > 2*bus.CoalesceMax {
		return
	}
	// Repeated bursts must not keep pushing the first probe past the limit.
	next := now.Add(bus.Coalesce)
	if limit := old.start().Add(time.Hour); limit.Before(next) {
		next = limit
	}
	p.wait = pairWait{
		session: session, conv: conv, anchor: anchor,
		since: now, next: next,
		first: old.start(), turn: old.turn,
	}
}

func (w pairWait) start() time.Time {
	if w.first.IsZero() {
		return w.since
	}
	return w.first
}

func (p *codexPair) clear(session string) {
	p.gap = pairWait{}
	if p.wait.session != session {
		return
	}
	since := p.wait.since.UnixNano()
	p.wait = pairWait{}
	f, hints, _ := p.open(session)
	if f != nil {
		defer f.Close()
		if hints[p.side].Since == since {
			hints[p.side] = pairHint{}
			_ = hints.save(f)
		}
	}
}

// A separate Codex process reports an unfinished turn as interrupted.
// Don't wait on a prior crash, a series of subsequent user prompts, or
// an unbounded turn whose end we might never observe.
func (p *codexPair) busy(t codexTurn, now time.Time) bool {
	w := &p.wait
	// The first prompt can predate its MCP process by a rounded second.
	// A previous process shutting down can look just like Escape.
	if t.ID == "" || t.StartedAt < p.started.Unix()-2 {
		return false
	}
	if t.Status == "interrupted" && t.CompletedAt != nil {
		// Esc stops queue delivery. Forget the aborted turn so that the
		// first turn after resume has its own chance to drain the mail.
		w.turn = ""
	} else {
		if t.CompletedAt != nil || (t.Status != "inProgress" && t.Status != "interrupted") ||
			now.Sub(w.start()) >= time.Hour || (w.turn != "" && w.turn != t.ID) {
			return false
		}
		w.turn = t.ID
	}
	delays := [...]time.Duration{5, 15, 30, 60}
	w.next = now.Add(delays[min(w.probes, len(delays)-1)] * time.Second)
	w.probes++
	return true
}

// Return false for the single-inbox fallback. The kernel drops the lock on
// exit. A contending bridge retries on the next pump tick, without waiting
// for the other bridge inside check_inbox.
func (s *Server) pairReminder(ctx context.Context, h *codexHost, session string, conv uint64) bool {
	p := h.pair
	now := time.Now()
	w := &p.wait
	if w.session != session {
		*w = pairWait{session: session, since: now, next: now.Add(bus.Coalesce)}
	}
	f, hints, err := p.open(session)
	if err != nil {
		return false
	}
	if f == nil {
		if w.blocked.IsZero() {
			w.blocked = now
		}
		return now.Sub(w.blocked) < 25*time.Second
	}
	defer f.Close()
	own, peer := &hints[p.side], &hints[1-p.side]
	// Time spent locked out did not give the peer a chance to see us.
	// Allow one retry in case both wake on the same tick after recovery.
	if !w.blocked.IsZero() && own.Since != w.since.UnixNano() {
		w.next = now.Add(2 * bus.Coalesce)
	}
	w.blocked = time.Time{}
	if own.Since == w.since.UnixNano() && own.Covered != 0 {
		s.reminded(h, session, time.Unix(0, own.Covered), false)
		p.wait = pairWait{}
		return true
	}
	*own = pairHint{Since: w.since.UnixNano(), Seen: now.UnixNano()}
	if hints.save(f) != nil {
		return false
	}
	if now.Before(w.next) || h.paused() {
		return true
	}
	snap := s.inspectQueue(ctx, h, session, p, p.timeouts < 2, "")
	if snap.timeout {
		p.timeouts++
		if p.timeouts == 2 {
			s.log.Printf("Codex status timed out twice. Skipping turn checks until this bridge restarts.")
		}
	} else if snap.turn.ID != "" {
		p.timeouts = 0
	}
	if s.check(session, conv) != nil || s.pullOnly.Load() || ctx.Err() != nil {
		return true
	}
	found := snap.own || snap.joint
	if !found {
		// An earlier notification can direct the reader to this inbox.
		// Keep checking delivery until the reader actually drains it.
		if snap.peer && now.Sub(w.start()) < time.Hour {
			w.next = now.Add(time.Second * time.Duration(5<<min(w.peerProbes, 3)))
			w.peerProbes++
			return true
		}
		w.peerProbes = 0
		if p.busy(snap.turn, now) {
			return true
		}
		notice := h.notice() + latePeer
		if !snap.peer && peer.fresh(time.Now()) {
			notice = p.notice()
		}
		if err := h.queue(ctx, session, notice); err != nil {
			s.log.Printf("Codex paired reminder: %v", err)
			h.failed()
			return true
		}
		snap.joint = notice == p.notice()
	}
	sent := time.Now()
	s.reminded(h, session, sent, found)
	*own = pairHint{}
	if snap.joint && peer.fresh(now) {
		peer.Covered = sent.UnixNano()
	}
	_ = hints.save(f)
	p.wait = pairWait{}
	return true
}
