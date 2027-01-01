package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
)

const (
	longTurnMinimum  = 10 * time.Minute
	longTurnCooldown = 30 * time.Minute
	longTurnIdle     = 30 * time.Minute
)

var longTurnTool = schema{
	"name":        "long_turn_hint",
	"description": "Optional Codex PostToolUse hook only. Does not read or deliver mail.",
	"inputSchema": schema{"type": "object", "required": []string{"session", "turn", "tool", "call"}, "properties": schema{
		"session": schema{"type": "string"}, "turn": schema{"type": "string"}, "tool": schema{"type": "string"}, "call": schema{"type": "string"},
	}, "additionalProperties": false},
}

type longTurn struct {
	// A queue completion must never wait behind a long check_inbox.
	mu                                sync.Mutex
	session, turn                     string
	conv                              uint64
	first, active, sampled, published time.Time
	due                               int
	queuedFor                         string
	queued                            []queuedStop
	reads                             atomic.Uint64
	lowering                          bool
}

type queuedStop struct {
	thread string
	at     time.Time
}

var hintThread = regexp.MustCompile(`^thr_[a-f0-9]{24}$`)

// Direct P0s have already gone into Codex's queue. The inbox won't
// return them. Keep generated pointers by chat, even before its first tool.
// Registration can repeat mid-turn. Keep arrivals since the last checkpoint
// across a turn change: the new turn may still be running its first command.
func (l *longTurn) queuedP0(session string, msgs []bus.Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if session == "" {
		return
	}
	for _, m := range msgs {
		if m.Priority != "p0" || !hintThread.MatchString(m.ThreadID) {
			continue
		}
		if l.queuedFor != session {
			l.queuedFor, l.queued = session, nil
		}
		stop := queuedStop{m.ThreadID, codexNow()}
		if i := slices.IndexFunc(l.queued, func(p queuedStop) bool { return p.thread == m.ThreadID }); i >= 0 {
			l.queued[i] = stop
		} else {
			l.queued = append(l.queued, stop)
		}
	}
}

// A paused pump may have counted mail already. A concurrent read
// invalidates that count even if it finished before we took the lock.
type pausedCount struct {
	n     int
	reads uint64
}

// Called by the ordinary pump, even on Midturn ticks. Never claim a
// letter to count it. No additional request for young turns.
func (s *Server) sampleHint(ctx context.Context, h *codexHost, id string, conv uint64, paused *pausedCount) {
	l := h.long
	now := codexNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.session != id || l.conv != conv || now.Sub(l.first) < longTurnMinimum || now.Sub(l.active) > longTurnIdle || s.pullOnly.Load() {
		return
	}
	var n int
	var err error
	if paused != nil {
		if paused.reads != l.reads.Load() {
			return
		}
		n = paused.n
	} else {
		poll, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		n, _, err = s.c.Urgent(poll)
	}
	if err != nil || n < 0 {
		if !l.sampled.IsZero() && h.pair != nil {
			h.hintCache(id, func(state *hintLatch, side int) string { state.Offers[side] = hintOffer{}; return "" })
		}
		l.sampled = time.Time{}
		return
	}
	h.recordSample(id, n, now)
}

// Publish fresh counts by turn so either hook can speak for both sides,
// even when the other hook misses this tool. Never share P0 pointers.
func (h *codexHost) recordSample(id string, n int, now time.Time) {
	l := h.long
	unchanged := l.due == n && !l.sampled.IsZero()
	l.due, l.sampled = n, now
	if unchanged && !l.lowering && (n == 0 || h.pair == nil || now.Sub(l.published) < 2*bus.Coalesce) {
		return
	}
	h.hintCache(id, func(st *hintLatch, side int) string {
		st.observe(side, n, now)
		l.lowering = st.Lower[side] != 0
		if h.pair != nil {
			st.Offers[side] = hintOffer{turnKey(l.turn), now.UnixNano(), n}
			l.published = now
		}
		return ""
	})
}

func turnKey(turn string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(turn))) }

// Reads and replies can consume mail between polls. Suppress stale
// snapshots immediately, then let the pump recount any remainder.
func (h *codexHost) hintRead(session, thread string) {
	if h == nil || h.long == nil || session == "" {
		return
	}
	l := h.long
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads.Add(1)
	if thread != "" && l.queuedFor == session {
		l.queued = slices.DeleteFunc(l.queued, func(p queuedStop) bool { return p.thread == thread })
	}
	if l.session == session {
		l.sampled = time.Time{}
	}
	// Clear the baseline even before the first hook after a restart.
	// Keep Sent so a successful read cannot bypass the quiet period.
	h.hintCache(session, func(state *hintLatch, side int) string {
		state.Offers[side] = hintOffer{}
		state.Last[side] = 0
		state.Lower[side] = 0
		return ""
	})
}

type hintEvent struct{ Session, Turn, Tool, Call string }

// A missed hook costs a hint opportunity, never a queued reminder. Start
// the clock conservatively at the first observed tool in this turn.
func (s *Server) longTurnHint(p callParams) string {
	const quiet = "{}"
	h := notifyHost(s.currentHost())
	id, sub := codexConversation(p.Meta)
	var e hintEvent
	if h == nil || h.long == nil || id == "" || sub || h.unbound() || !h.named(id) ||
		json.Unmarshal(p.Arguments, &e) != nil || e.Session != id || e.Turn == "" || e.Tool == "" || e.Call == "" ||
		strings.HasSuffix(e.Tool, "__check_inbox") || strings.HasSuffix(e.Tool, "__wait_for_reply") ||
		strings.HasSuffix(e.Tool, "__send_message") || strings.HasSuffix(e.Tool, "__get_thread") ||
		strings.HasSuffix(e.Tool, "__hold_inbox") || strings.HasSuffix(e.Tool, "__long_turn_hint") ||
		!h.inboxMu.TryLock() {
		return quiet
	}
	defer h.inboxMu.Unlock()
	l, now := h.long, codexNow()
	if !l.mu.TryLock() {
		return quiet
	}
	defer l.mu.Unlock()
	conv := s.convNow()
	if s.check(id, conv) != nil {
		return quiet
	}
	if l.session == id && l.queuedFor == id && l.turn != e.Turn {
		// A pointer queued after the previous checkpoint can belong to the new turn.
		l.queued = slices.DeleteFunc(l.queued, func(p queuedStop) bool { return p.at.Before(l.active) })
	}
	l.active = now
	if l.turn != e.Turn || l.session != id || l.conv != conv || now.Before(l.first) {
		l.turn, l.first, l.session, l.conv = e.Turn, now, id, conv
		l.sampled = time.Time{}
		return quiet
	}
	if now.Sub(l.first) < longTurnMinimum || s.pullOnly.Load() || h.spent.Load() {
		return quiet
	}
	if hold := s.focusHold.Load(); hold != nil && hold.ID == id && hold.HoldUntil.After(now) {
		return quiet
	}
	msg := h.joinHint(id, e, now)
	if msg == "" || s.check(id, l.conv) != nil {
		return quiet
	}
	out, _ := json.Marshal(schema{"hookSpecificOutput": schema{"hookEventName": "PostToolUse", "additionalContext": msg}})
	return string(out)
}

// A separate latch keeps this path independent of queue coverage. Store
// only opaque fingerprints, counts and timing, never tool inputs or mail.
type hintLatch struct {
	Sent, Lower [2]int64
	Last        [2]int
	Offers      [2]hintOffer
	Event       string
}
type hintOffer struct {
	Turn  string
	At    int64
	Count int
}

func (st *hintLatch) observe(i, n int, now time.Time) {
	if n >= st.Last[i] {
		st.Lower[i] = 0
		return
	}
	since := time.Unix(0, st.Lower[i])
	if st.Lower[i] == 0 || now.Before(since) {
		st.Lower[i] = now.UnixNano()
	} else if now.Sub(since) > client.Lease+bus.Coalesce {
		st.Last[i] = n
		st.Lower[i] = 0
	}
}

func (h *codexHost) hintCache(id string, edit func(*hintLatch, int) string) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	side, scope := 0, h.serverName
	dir = filepath.Join(dir, "birdie", "long-turn")
	if h.pair != nil {
		side, scope = h.pair.side, h.pair.name
		dir = filepath.Join(h.pair.dir, "long-turn")
	}
	if os.MkdirAll(dir, 0700) != nil {
		return ""
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return ""
	}
	key := sha256.Sum256([]byte(os.Getenv("CODEX_HOME") + "\x00" + scope + "\x00" + id))
	path := filepath.Join(dir, fmt.Sprintf("%x", key))
	f, err := lockHints(path)
	// Both hooks run concurrently. Give the other writer a bounded chance
	// to finish the small write without holding up a tool on a busy disk.
	if err == nil && f == nil {
		time.Sleep(time.Millisecond)
		f, err = lockHints(path)
	}
	if err != nil || f == nil {
		return ""
	}
	defer f.Close()
	var state hintLatch
	if err := json.NewDecoder(io.LimitReader(f, 2048)).Decode(&state); err != nil {
		state = hintLatch{}
	}
	before := state
	msg := edit(&state, side)
	if before == state {
		return msg
	}
	data, _ := json.Marshal(state)
	if _, err = f.WriteAt(data, 0); err != nil || f.Truncate(int64(len(data))) != nil {
		return ""
	}
	return msg
}

func (h *codexHost) joinHint(id string, e hintEvent, now time.Time) string {
	l := h.long
	var stops []queuedStop
	if l.queuedFor == id {
		stops = l.queued[:min(4, len(l.queued))]
	}
	n := l.due
	if age := now.Sub(l.sampled); age < 0 || age > 4*bus.Coalesce {
		n = 0
	}
	if n == 0 && len(stops) == 0 {
		return ""
	}
	event := fmt.Sprintf("%x", sha256.Sum256([]byte(e.Turn+"\x00"+e.Call)))
	text := h.hintCache(id, func(state *hintLatch, side int) string {
		if state.Event == event {
			return ""
		}
		take := func(i, n int) int {
			age := now.Sub(time.Unix(0, state.Sent[i]))
			if age < 0 {
				state.Sent[i], state.Last[i] = 0, 0
			}
			if n <= state.Last[i] || (age >= 0 && age < longTurnCooldown && state.Sent[i] != 0) {
				return 0
			}
			return n
		}
		n = take(side, n)
		if n == 0 && len(stops) == 0 {
			return ""
		}
		peer := state.Offers[1-side]
		elapsed := now.Sub(time.Unix(0, peer.At))
		together := h.pair != nil && peer.Turn == turnKey(e.Turn) && elapsed >= 0 && elapsed <= 4*bus.Coalesce
		names := [2]string{h.tool("check_inbox"), ""}
		if h.pair != nil {
			names = [2]string{"birdie.check_inbox", h.pair.name + ".check_inbox"}
		}
		var parts []string
		for _, stop := range stops {
			parts = append(parts, fmt.Sprintf("A P0 was queued for this chat. If still unread, use %s with thread_id %s.", h.tool("get_thread"), stop.thread))
		}
		announce := func(i, count int) {
			if count > 0 {
				parts = append(parts, fmt.Sprintf("Use %s (%d priority or unranked).", names[i], count))
				state.Last[i], state.Lower[i] = count, 0
				state.Sent[i] = now.UnixNano()
			}
		}
		announce(side, n)
		if together {
			announce(1-side, take(1-side, peer.Count))
		}
		state.Event = event
		return "Birdie priority mail waiting. At the next safe checkpoint, follow these steps once and resume your task. " + strings.Join(parts, " ")
	})
	if text != "" {
		l.queued = l.queued[len(stops):]
	}
	return text
}
