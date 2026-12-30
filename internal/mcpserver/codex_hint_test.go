//go:build darwin || linux

package mcpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestLongTurnHookIsOptInAndOnlyForCodex(t *testing.T) {
	s, _, _, out := bridge(t)
	for _, on := range []string{"", "1"} {
		t.Setenv("BIRDIE_CODEX_LONG_TURN", on)
		for _, host := range []string{"codex", "claude", "other", "grok"} {
			s.host = DetectHost(host, HostOptions{})
			out.Reset()
			s.handle(t.Context(), request{Method: "tools/list", ID: json.RawMessage("1")})
			if bytes.Contains(out.Bytes(), []byte(`"long_turn_hint"`)) != (host == "codex" && on == "1") {
				t.Fatalf("catalog for %s with %q", host, on)
			}
		}
	}
}

func hintSetup(t *testing.T, server string, paired bool) (*Server, *codexHost) {
	t.Helper()
	s, _, _, _ := bridge(t)
	t.Setenv("BIRDIE_CODEX_LONG_TURN", "1")
	t.Setenv("BIRDIE_CODEX_PAIR", "")
	if paired {
		t.Setenv("BIRDIE_CODEX_PAIR", "birdie_main")
	}
	h := DetectHost("codex", HostOptions{ServerName: server}).(*codexHost)
	h.thread = "s1"
	s.host = h
	return s, h
}

func hintNow(t *testing.T) *time.Time {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	old := codexNow
	n := time.Now()
	codexNow = func() time.Time { return n }
	t.Cleanup(func() { codexNow = old })
	return &n
}

func hintCall(tool, turn, call string) callParams {
	args, _ := json.Marshal(hintEvent{Tool: tool, Turn: turn, Call: call})
	return callParams{Meta: json.RawMessage(`{"threadId":"s1"}`), Arguments: args, Name: "long_turn_hint"}
}

func dueLetter(s *Server, h *codexHost, id, priority string) {
	h.long.observe(s, "s1", s.convNow(), []bus.Message{{ID: id, Priority: priority, From: "hidden-sender", Content: "hidden-body"}})
}

func TestLongTurnRemainsQuietUntilPriorityMailAndTenMinutes(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	p := hintCall("Bash", "turn", "1")
	quiet := func() {
		t.Helper()
		if got := s.longTurnHint(p); got != "{}" {
			t.Fatal(got)
		}
	}
	quiet()
	dueLetter(s, h, "private-id", "p1")
	*n = n.Add(10*time.Minute - time.Second)
	quiet()
	*n = n.Add(time.Second)
	for _, prio := range []string{"p3", ""} {
		dueLetter(s, h, "x", prio)
		quiet()
	}
	dueLetter(s, h, "private-id", "p1")
	for _, tool := range []string{"mcp__birdie__check_inbox", "mcp__birdie_main__hold_inbox", "mcp__birdie__wait_for_reply", "mcp__birdie__long_turn_hint"} {
		p = hintCall(tool, "turn", "2")
		quiet()
	}
	p = hintCall("Bash", "turn", "3")
	for _, meta := range []string{`{}`, `{"threadId":"other"}`, `{"threadId":"child","sessionId":"s1"}`} {
		p.Meta = json.RawMessage(meta)
		quiet()
	}
	p = hintCall("Bash", "turn", "4")
	h.root = "child"
	quiet()
	h.root = ""
	s.pullOnly.Store(true)
	quiet()
	s.pullOnly.Store(false)
	s.focusHold.Store(&bus.Session{ID: "s1", HoldUntil: n.Add(time.Hour)})
	quiet()
	s.focusHold.Store(nil)
	h.inboxMu.Lock()
	quiet()
	h.inboxMu.Unlock()
	h.pending = "s1"
	got := s.longTurnHint(p)
	if !strings.Contains(got, "1 P1") || !strings.Contains(got, "check_inbox") || strings.Contains(got, "private") || strings.Contains(got, "hidden") || h.pending != "s1" {
		t.Fatal(got, h.pending)
	}
	quiet()
	*n = n.Add(time.Hour)
	quiet()
	dueLetter(s, h, "second", "p0")
	p = hintCall("Bash", "fresh", "a")
	quiet()
	*n = n.Add(10 * time.Minute)
	if got = s.longTurnHint(p); !strings.Contains(got, "1 P0") {
		t.Fatal(got)
	}
}

func TestLongTurnPairJoinsInEitherOrderAndRemembersAfterRestart(t *testing.T) {
	for _, order := range []int{0, 1} {
		t.Run([]string{"local", "shared"}[order], func(t *testing.T) {
			n := hintNow(t)
			var s [2]*Server
			var h [2]*codexHost
			setup := func() {
				for i, server := range []string{"birdie", "birdie_main"} {
					s[i], h[i] = hintSetup(t, server, true)
					dueLetter(s[i], h[i], "ID"+server, "p1")
					s[i].longTurnHint(hintCall("Bash", "turn", "start"))
				}
				*n = n.Add(11 * time.Minute)
			}
			setup()
			pair := func(call string) string {
				p := hintCall("Bash", "turn", call)
				if got := s[order].longTurnHint(p); got != "{}" {
					t.Fatal(got)
				}
				return s[1-order].longTurnHint(p)
			}
			got := pair("a")
			if strings.Count(got, "check_inbox") != 2 || !strings.Contains(got, "birdie_main.check_inbox") || !strings.Contains(got, "birdie.check_inbox") {
				t.Fatal(got)
			}
			setup()
			if got = pair("b"); got != "{}" {
				t.Fatal("restart repeated", got)
			}
			dueLetter(s[order], h[order], "second", "p1")
			if got = pair("c"); got != "{}" {
				t.Fatal("cooldown", got)
			}
			*n = n.Add(20 * time.Minute)
			if got = pair("d"); got != "{}" {
				t.Fatal("same mail", got)
			}
			if got = s[order].longTurnHint(hintCall("Bash", "turn", "e")); strings.Count(got, "check_inbox") != 1 {
				t.Fatal("one new letter", got)
			}
			*n = n.Add(time.Hour)
			if got = pair("f"); got != "{}" {
				t.Fatal("unchanged after cooldown", got)
			}
		})
	}
}

func TestLongTurnHookDoesNotDeliverOrConsumeTheQueuedReminder(t *testing.T) {
	n := hintNow(t)
	s, st, m, out := bridge(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("BIRDIE_CODEX_LONG_TURN", "1")
	t.Setenv("BIRDIE_CODEX_PAIR", "")
	t.Setenv("CODEX_THREAD_ID", "s1")
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	h := DetectHost("codex", HostOptions{}).(*codexHost)
	h.thread = "s1"
	s.host = h
	p := hintCall("Bash", "turn", "call")
	s.longTurnHint(p)
	*n = n.Add(time.Hour)
	h.pending = "s1"
	dueLetter(s, h, m.ID, "p1")
	s.handle(t.Context(), request{ID: json.RawMessage("2"), Method: "tools/call", Params: json.RawMessage(`{"name":"long_turn_hint","_meta":{"threadId":"s1"},"arguments":{"turn":"turn","call":"call","tool":"Bash"}}`)})
	if !strings.Contains(out.String(), "1 P1") || strings.Contains(out.String(), m.ID) || status(t, st, m.ID) != bus.StatusQueued || h.pending != "s1" {
		t.Fatal("hint changed delivery", out.String())
	}
	out.Reset()
	s.handle(t.Context(), checkInbox)
	if !strings.Contains(out.String(), m.ID) || status(t, st, m.ID) != bus.StatusDelivered || h.long.due.Latest != "" {
		t.Fatal("check inbox", out.String())
	}
	*n = n.Add(time.Hour)
	if got := s.longTurnHint(p); got != "{}" {
		t.Fatal("stale hint", got)
	}
}

func TestLongTurnConcurrentHooksGiveOneHint(t *testing.T) {
	n := hintNow(t)
	a, ha := hintSetup(t, "birdie", true)
	b, hb := hintSetup(t, "birdie_main", true)
	for _, s := range []*Server{a, b} {
		s.longTurnHint(hintCall("Bash", "turn", "start"))
	}
	for i := range 20 {
		*n = n.Add(time.Hour)
		id := fmt.Sprint(i)
		dueLetter(a, ha, "a"+id, "p1")
		dueLetter(b, hb, "b"+id, "p1")
		var got string
		for j := range 3 {
			p := hintCall("Bash", "turn", fmt.Sprintf("%d-%d", i, j))
			ch := make(chan string, 2)
			for _, s := range []*Server{a, b} {
				go func() { ch <- s.longTurnHint(p) }()
			}
			got += <-ch
			got += <-ch
		}
		if strings.Count(got, "additionalContext") != 1 || strings.Count(got, "check_inbox") != 2 {
			t.Fatalf("pair %d: %s", i, got)
		}
	}
}

func TestLongTurnTiedTimestampsAndAConversationChange(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	p := hintCall("Bash", "first", "one")
	s.longTurnHint(p)
	*n = n.Add(10 * time.Minute)
	a, b := bus.Message{ID: "1", Priority: "p1"}, bus.Message{ID: "2", Priority: "p1"}
	h.long.observe(s, "s1", s.convNow(), []bus.Message{a, b})
	if got := s.longTurnHint(p); !strings.Contains(got, "2 P1") {
		t.Fatal(got)
	}
	*n = n.Add(time.Hour)
	h.long.observe(s, "s1", s.convNow(), []bus.Message{b, a})
	if got := s.longTurnHint(p); got != "{}" {
		t.Fatal("order changed", got)
	}
	dueLetter(s, h, "3", "p1")
	s.c.SetSession("other")
	if got := s.longTurnHint(p); got != "{}" {
		t.Fatal("chat switched", got)
	}
}
