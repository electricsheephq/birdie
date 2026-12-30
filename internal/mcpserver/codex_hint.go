package mcpserver

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"birdie/internal/bus"
)

const (
	longTurnMinimum  = 10 * time.Minute
	longTurnCooldown = 30 * time.Minute
)

var longTurnTool = schema{
	"name":        "long_turn_hint",
	"description": "Optional Codex PostToolUse hook only. Does not read or deliver mail.",
	"inputSchema": schema{"type": "object", "required": []string{"turn", "tool", "call"}, "properties": schema{
		"turn": schema{"type": "string"}, "tool": schema{"type": "string"}, "call": schema{"type": "string"},
	}, "additionalProperties": false},
}

type longTurn struct {
	session, turn string
	conv          uint64
	first         time.Time
	due           hintCount
	quietUntil    time.Time
	spoken        string
}

// Use only mail already returned by the normal notification pump. Never
// claim messages from a hook or include their contents in developer context.
type hintCount struct {
	P0, P1 int
	Latest string
}

func (l *longTurn) observe(s *Server, session string, conv uint64, given []bus.Message) {
	if l.session != "" && (l.session != session || l.conv != conv) {
		*l = longTurn{}
	}
	l.session, l.conv = session, conv
	l.due = hintCount{}
	var newest time.Time
	for _, m := range given {
		if s.focusHeld(session, m) {
			continue
		}
		switch m.Priority {
		case "p0":
			l.due.P0++
		case "p1":
			l.due.P1++
		default:
			continue
		}
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(m.ID)))
		if m.CreatedAt.After(newest) || (m.CreatedAt.Equal(newest) && digest > l.due.Latest) {
			newest = m.CreatedAt
			l.due.Latest = digest
		}
	}
}

type hintEvent struct{ Turn, Tool, Call string }

// A missed hook costs a hint opportunity, never a queued reminder. Start
// the clock conservatively at the first observed tool in this turn.
func (s *Server) longTurnHint(p callParams) string {
	const quiet = "{}"
	h := notifyHost(s.currentHost())
	id, sub := codexConversation(p.Meta)
	var e hintEvent
	if h == nil || h.long == nil || id == "" || sub || h.unbound() || !h.named(id) ||
		json.Unmarshal(p.Arguments, &e) != nil || e.Turn == "" || e.Tool == "" || e.Call == "" ||
		strings.HasSuffix(e.Tool, "__check_inbox") || strings.HasSuffix(e.Tool, "__wait_for_reply") ||
		strings.HasSuffix(e.Tool, "__hold_inbox") || strings.HasSuffix(e.Tool, "__long_turn_hint") ||
		!h.inboxMu.TryLock() {
		return quiet
	}
	defer h.inboxMu.Unlock()
	l, now := h.long, codexNow()
	if l.turn != e.Turn || now.Before(l.first) {
		l.turn, l.first = e.Turn, now
		return quiet
	}
	if now.Sub(l.first) < longTurnMinimum || now.Before(l.quietUntil) ||
		l.due.Latest == "" || l.spoken == l.due.Latest || l.session != id || s.pullOnly.Load() ||
		s.check(id, l.conv) != nil || h.spent.Load() {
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
	Sent   int64
	Last   [2]string
	Offers [2]hintOffer
}
type hintOffer struct {
	Event string
	At    int64
	Count hintCount
}

func (h *codexHost) joinHint(id string, e hintEvent, now time.Time) string {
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
	if err := json.NewDecoder(io.LimitReader(f, 2048)).Decode(&state); err != nil && err != io.EOF {
		return ""
	}
	due := h.long.due
	if state.Last[side] == due.Latest {
		h.long.spoken = due.Latest
		return ""
	}
	if state.Sent != 0 && now.Sub(time.Unix(0, state.Sent)) < longTurnCooldown {
		h.long.quietUntil = time.Unix(0, state.Sent).Add(longTurnCooldown)
		return ""
	}
	event := fmt.Sprintf("%x", sha256.Sum256([]byte(e.Turn+"\x00"+e.Call)))
	prev := state.Offers[side]
	state.Offers[side] = hintOffer{event, now.UnixNano(), due}
	peer := state.Offers[1-side]
	together := h.pair != nil && peer.Event == event && now.Sub(time.Unix(0, peer.At)) < 2*time.Second
	// Paired hooks may run in either order. With one active inbox, allow
	// the other hook one chance to join, then report on the next tool.
	var text string
	if h.pair == nil || together || (prev.Count.Latest == due.Latest && prev.Event != event) {
		names := [2]string{h.tool("check_inbox"), ""}
		if h.pair != nil {
			names = [2]string{"birdie.check_inbox", h.pair.name + ".check_inbox"}
		}
		var parts []string
		for i, o := range state.Offers {
			if i != side && !together {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s (%d P0, %d P1)", names[i], o.Count.P0, o.Count.P1))
			state.Last[i] = o.Count.Latest
		}
		text = "Birdie priority mail waiting. At a safe checkpoint, use " + strings.Join(parts, " and ") + "."
		state.Sent = now.UnixNano()
		state.Offers = [2]hintOffer{}
	}
	data, _ := json.Marshal(state)
	if _, err = f.WriteAt(data, 0); err != nil || f.Truncate(int64(len(data))) != nil {
		return ""
	}
	if text != "" {
		h.long.spoken = due.Latest
		h.long.quietUntil = now.Add(longTurnCooldown)
	}
	return text
}
