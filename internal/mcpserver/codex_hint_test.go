//go:build darwin || linux

package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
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
	args, _ := json.Marshal(hintEvent{Session: "s1", Tool: tool, Turn: turn, Call: call})
	return callParams{Meta: json.RawMessage(`{"threadId":"s1"}`), Arguments: args, Name: "long_turn_hint"}
}

func sampled(h *codexHost, n int) {
	h.recordSample("s1", n, codexNow())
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
	sampled(h, 1)
	*n = n.Add(10*time.Minute - time.Second)
	quiet()
	*n = n.Add(time.Second)
	sampled(h, 0)
	quiet()
	sampled(h, 1)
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
	if !strings.Contains(got, "1 priority") || !strings.Contains(got, "check_inbox") || strings.Contains(got, "private") || strings.Contains(got, "hidden") || h.pending != "s1" {
		t.Fatal(got, h.pending)
	}
	quiet()
	*n = n.Add(time.Hour)
	quiet()
	sampled(h, 2)
	p = hintCall("Bash", "fresh", "a")
	quiet()
	*n = n.Add(10 * time.Minute)
	if got = s.longTurnHint(p); got != "{}" {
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
					s[i].longTurnHint(hintCall("Bash", "turn", "start"))
				}
				*n = n.Add(11 * time.Minute)
				for _, host := range h {
					sampled(host, 1)
				}
			}
			setup()
			pair := func(call string) string {
				p := hintCall("Bash", "turn", call)
				got := s[order].longTurnHint(p)
				if next := s[1-order].longTurnHint(p); next != "{}" {
					t.Fatal(next)
				}
				return got
			}
			got := pair("a")
			if strings.Count(got, "check_inbox") != 2 || !strings.Contains(got, "birdie_main.check_inbox") || !strings.Contains(got, "birdie.check_inbox") {
				t.Fatal(got)
			}
			setup()
			if got = pair("b"); got != "{}" {
				t.Fatal("restart repeated", got)
			}
			sampled(h[order], 2)
			if got = pair("c"); got != "{}" {
				t.Fatal("cooldown", got)
			}
			*n = n.Add(20 * time.Minute)
			sampled(h[order], 2)
			if got = pair("d"); strings.Count(got, "check_inbox") != 1 {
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
	sampled(h, 1)
	s.handle(t.Context(), request{ID: json.RawMessage("2"), Method: "tools/call", Params: json.RawMessage(`{"name":"long_turn_hint","_meta":{"threadId":"s1"},"arguments":{"session":"s1","turn":"turn","call":"call","tool":"Bash"}}`)})
	if !strings.Contains(out.String(), "1 priority") || strings.Contains(out.String(), m.ID) || status(t, st, m.ID) != bus.StatusQueued || h.pending != "s1" {
		t.Fatal("hint changed delivery", out.String())
	}
	out.Reset()
	s.handle(t.Context(), checkInbox)
	if !strings.Contains(out.String(), m.ID) || status(t, st, m.ID) != bus.StatusDelivered || !h.long.sampled.IsZero() {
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
		sampled(ha, i+1)
		sampled(hb, i+1)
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

func TestLongTurnStableCountAndAConversationChange(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	p := hintCall("Bash", "first", "one")
	s.longTurnHint(p)
	*n = n.Add(10 * time.Minute)
	sampled(h, 2)
	if got := s.longTurnHint(p); !strings.Contains(got, "2 priority") {
		t.Fatal(got)
	}
	*n = n.Add(time.Hour)
	sampled(h, 2)
	if got := s.longTurnHint(p); got != "{}" {
		t.Fatal("order changed", got)
	}
	sampled(h, 3)
	s.c.SetSession("other")
	if got := s.longTurnHint(p); got != "{}" {
		t.Fatal("chat switched", got)
	}
}

func TestLongTurnRealPump(t *testing.T) {
	for _, scenario := range []string{"queue", "behind", "wait", "reply", "failed", "slow", "paused", "first", "new-turn", "read-again"} {
		t.Run(scenario, func(t *testing.T) {
			n := hintNow(t)
			s, st, seed, out := bridge(t)
			ctx := t.Context()
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("BIRDIE_CODEX_LONG_TURN", "1")
			t.Setenv("BIRDIE_CODEX_PAIR", "")
			t.Setenv("CODEX_THREAD_ID", "s1")
			if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\n[ \"$1\" = queue ]\n"), 0755); err != nil {
				t.Fatal(err)
			}
			h := DetectHost("codex", HostOptions{}).(*codexHost)
			h.thread = "s1"
			s.host = h
			s.handle(ctx, checkInbox)
			if status(t, st, seed.ID) != bus.StatusDelivered {
				t.Fatal(out.String())
			}
			call := func(name string, args schema) {
				t.Helper()
				out.Reset()
				data, _ := json.Marshal(schema{"name": name, "arguments": args})
				s.handle(ctx, request{ID: json.RawMessage("8"), Method: "tools/call", Params: data})
				if strings.Contains(out.String(), `"isError":true`) {
					t.Fatal(out.String())
				}
			}
			seq := 0
			send := func(priority string) bus.Message {
				t.Helper()
				seq++
				m := bus.Message{ID: fmt.Sprintf("msg_%d", seq), ThreadID: fmt.Sprintf("thr_%024x", seq), Priority: priority, Content: "private", From: "peer", To: "claude", ToSession: "s1", Status: bus.StatusQueued, CreatedAt: time.Now().Add(-2 * bus.DigestEvery)}
				if err := st.InsertMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			poll := func() []bus.Message {
				t.Helper()
				direct, err := s.notifyCodex(ctx, h, "s1", s.convNow())
				if err != nil {
					t.Fatal(err)
				}
				return direct
			}
			hook := hintCall("Bash", "turn", "start")
			if scenario != "first" {
				s.longTurnHint(hook)
				*n = n.Add(longTurnMinimum)
				s.longTurnHint(hintCall("Bash", "turn", "resume"))
			}
			hook = hintCall("Bash", "turn", "second")
			if scenario == "queue" || scenario == "first" || scenario == "new-turn" {
				m := send("p0")
				direct := poll()
				if len(direct) != 1 {
					t.Fatal("missing direct P0")
				}
				shown, _, err := h.pushClaim(ctx, "s1", bus.Turn, direct)
				if err != nil || len(shown) != 1 {
					t.Fatal(err)
				}
				s.newBatch(ctx).ack(shown[0])
				if scenario != "queue" {
					for range 2 {
						s.registerCodex(ctx, callParams{Meta: hook.Meta})
					}
					if got := s.longTurnHint(hintCall("Bash", "next", "open")); got != "{}" {
						t.Fatal("early pointer", got)
					}
					*n = n.Add(longTurnMinimum)
					hook = hintCall("Bash", "next", "due")
				}
				got := s.longTurnHint(hook)
				if !strings.Contains(got, m.ThreadID) || !strings.Contains(got, "get_thread") || strings.Contains(got, "check_inbox") || strings.Contains(got, "private") || status(t, st, m.ID) != bus.StatusDelivered {
					t.Fatal("queued P0", got)
				}
				if got := s.longTurnHint(hintCall("Bash", "next", "repeat")); got != "{}" {
					t.Fatal("repeated pointer", got)
				}
				call("get_thread", schema{"thread_id": m.ThreadID})
				return
			}
			if scenario == "behind" {
				send("p3")
				poll()
				if h.pending != "s1" || s.longTurnHint(hook) != "{}" {
					t.Fatal("expected just P3 reminder", h.pending)
				}
			}
			if scenario == "paused" {
				if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			m := send("p1")
			poll()
			switch scenario {
			case "slow":
				// Each tool lasts three minutes. Tick near the end, then
				// finish it while the last observation should still be fresh.
				*n = n.Add(177 * time.Second)
				poll()
				*n = n.Add(3 * time.Second)
				if got := s.longTurnHint(hook); !strings.Contains(got, "check_inbox") {
					t.Fatal("missed slow tool", got)
				}
				sampled(h, 0)
				*n = n.Add(30*time.Minute + time.Second)
				poll()
				if h.long.due != 0 {
					t.Fatal("still sampling after idle cutoff")
				}
				return
			case "paused":
				// Same count, no claim. The previous sample has expired.
				for range 4 {
					h.failed()
				}
				*n = n.Add(20 * time.Second)
				if !h.paused() || h.seen != 1 {
					t.Fatal("pause not established")
				}
				poll()
				if got := s.longTurnHint(hook); !strings.Contains(got, "check_inbox") || !h.paused() {
					t.Fatal("count lost during pause", got)
				}
				return
			case "read-again":
				if got := s.longTurnHint(hook); !strings.Contains(got, "check_inbox") {
					t.Fatal("initial hint", got)
				}
				call("wait_for_reply", schema{"thread_id": m.ThreadID, "timeout_seconds": 1})
				*n = n.Add(time.Minute)
				send("p1")
				poll()
				if got := s.longTurnHint(hintCall("Bash", "turn", "quiet")); got != "{}" {
					t.Fatal("cooldown lost", got)
				}
				*n = n.Add(29 * time.Minute)
				s.longTurnHint(hintCall("Bash", "turn", "resume-again"))
				poll()
				if got := s.longTurnHint(hintCall("Bash", "turn", "later")); !strings.Contains(got, "check_inbox") {
					t.Fatal("same-size replacement suppressed", got)
				}
				return
			case "behind":
				if got := s.longTurnHint(hook); !strings.Contains(got, "check_inbox") || h.pending != "s1" || status(t, st, m.ID) != bus.StatusQueued {
					t.Fatal("behind reminder", got)
				}
				return
			case "failed":
				stopped, cancel := context.WithCancel(ctx)
				cancel()
				s.handle(stopped, checkInbox)
				if h.long.sampled.IsZero() || status(t, st, m.ID) != bus.StatusQueued {
					t.Fatal("failed read cleared snapshot or took mail")
				}
				return
			case "wait":
				call("wait_for_reply", schema{"thread_id": m.ThreadID, "timeout_seconds": 1})
			case "reply":
				call("get_thread", schema{"thread_id": m.ThreadID})
				call("send_message", schema{"to": "peer", "in_reply_to": m.ID, "content": "reply"})
			}
			if got := status(t, st, m.ID); got != bus.StatusDelivered && got != bus.StatusReplied {
				t.Fatal("message was not taken", got, out.String())
			}
			if got := s.longTurnHint(hook); got != "{}" {
				t.Fatal("stale hint", got)
			}
		})
	}
}

func TestLongTurnDoesNotCountALeaseAsARead(t *testing.T) {
	now := time.Now()
	st := hintLatch{Last: [2]int{2, 0}}
	st.observe(0, 0, now)
	st.observe(0, 0, now.Add(client.Lease))
	st.observe(0, 2, now.Add(client.Lease+bus.Coalesce))
	if st.Last[0] != 2 || st.Lower[0] != 0 {
		t.Fatal(st)
	}
	for _, n := range []int{1, 0} {
		now = now.Add(time.Hour)
		st.observe(0, n, now)
		st.observe(0, n, now.Add(client.Lease+2*bus.Coalesce))
		if st.Last[0] != n {
			t.Fatal(st)
		}
	}
}

func TestLongTurnDoesNotSilenceALatePeerOrExposeItsOldCount(t *testing.T) {
	n := hintNow(t)
	a, ha := hintSetup(t, "birdie", true)
	b, hb := hintSetup(t, "birdie_main", true)
	for _, s := range []*Server{a, b} {
		s.longTurnHint(hintCall("Bash", "turn", "start"))
	}
	*n = n.Add(longTurnMinimum)
	sampled(ha, 1)
	if got := a.longTurnHint(hintCall("Bash", "turn", "1")); strings.Count(got, "check_inbox") != 1 {
		t.Fatal(got)
	}
	sampled(hb, 1)
	if got := b.longTurnHint(hintCall("Bash", "turn", "1")); got != "{}" {
		t.Fatal(got)
	}
	sampled(hb, 2)
	if got := b.longTurnHint(hintCall("Bash", "turn", "2")); !strings.Contains(got, "birdie_main.check_inbox (2") || strings.Count(got, "check_inbox") != 1 {
		t.Fatal(got)
	}
	*n = n.Add(time.Hour)
	sampled(ha, 2)
	sampled(hb, 3)
	hb.hintRead("s1", "")
	if got := a.longTurnHint(hintCall("Bash", "turn", "3")); strings.Count(got, "check_inbox") != 1 || strings.Contains(got, "birdie_main") {
		t.Fatal(got)
	}
}

func TestLongTurnCacheRecoversFromPartialWritesAndFutureTimes(t *testing.T) {
	for _, bad := range []string{"partial", "future"} {
		t.Run(bad, func(t *testing.T) {
			n := hintNow(t)
			s, h := hintSetup(t, "", false)
			s.longTurnHint(hintCall("Bash", "first", "start"))
			*n = n.Add(longTurnMinimum)
			sampled(h, 1)
			if bad == "partial" {
				root, _ := os.UserCacheDir()
				files, err := filepath.Glob(filepath.Join(root, "birdie", "long-turn", "*"))
				if err != nil || len(files) != 1 {
					t.Fatal(files, err)
				}
				if err = os.WriteFile(files[0], []byte(`{"Last":[1,`), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				h.hintCache("s1", func(st *hintLatch, i int) string { st.Sent[i] = n.Add(time.Hour).UnixNano(); st.Last[i] = 1; return "" })
			}
			if got := s.longTurnHint(hintCall("Bash", "first", "tool")); !strings.Contains(got, "check_inbox") {
				t.Fatal(got)
			}
		})
	}
}

func TestLongTurnRejectsChildBeforeChangingTheParentClock(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	s.longTurnHint(hintCall("Bash", "parent", "start"))
	*n = n.Add(longTurnMinimum)
	sampled(h, 1)
	for _, meta := range []string{`{"threadId":"child"}`, `{"threadId":"child","sessionId":"s1"}`, `{"x-codex-turn-metadata":{"session_id":"s1","thread_id":"child"}}`} {
		c := hintCall("Bash", "other", "1")
		c.Meta = json.RawMessage(meta)
		if got := s.longTurnHint(c); got != "{}" || h.long.turn != "parent" {
			t.Fatal(meta, got)
		}
	}
	if got := s.longTurnHint(hintCall("Bash", "parent", "2")); !strings.Contains(got, "check_inbox") {
		t.Fatal(got)
	}
}

func TestLongTurnReadBeatsDelayedNewsAndResetsTheCache(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	s.longTurnHint(hintCall("Bash", "turn", "start"))
	*n = n.Add(longTurnMinimum)
	sampled(h, 1)
	if got := s.longTurnHint(hintCall("Bash", "turn", "due")); !strings.Contains(got, "check_inbox") {
		t.Fatal(got)
	}
	counted := pausedCount{1, h.long.reads.Load()}
	h.hintRead("s1", "thr_000000000000000000000001")
	s.sampleHint(t.Context(), h, "s1", s.convNow(), &counted)
	if !h.long.sampled.IsZero() {
		t.Fatal("late count undid a read")
	}
	// Restart while a replacement letter is waiting. The cooldown remains.
	s, h = hintSetup(t, "", false)
	s.longTurnHint(hintCall("Bash", "new", "start"))
	*n = n.Add(longTurnMinimum)
	sampled(h, 1)
	if got := s.longTurnHint(hintCall("Bash", "new", "early")); got != "{}" {
		t.Fatal(got)
	}
	*n = n.Add(longTurnCooldown - longTurnMinimum)
	sampled(h, 1)
	if got := s.longTurnHint(hintCall("Bash", "new", "due")); !strings.Contains(got, "check_inbox") {
		t.Fatal("lost replacement", got)
	}
}

func TestLongTurnOnlyNamesStopsQueuedForThisChat(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	p := bus.Message{Priority: "p0", ThreadID: "thr_000000000000000000000001"}
	h.long.queuedP0("s1", []bus.Message{p})
	h.hintRead("s1", p.ThreadID)
	s.longTurnHint(hintCall("Bash", "turn", "start"))
	*n = n.Add(longTurnMinimum)
	if got := s.longTurnHint(hintCall("Bash", "turn", "read")); got != "{}" {
		t.Fatal("already read", got)
	}
	h.long.queuedP0("other", []bus.Message{p})
	if got := s.longTurnHint(hintCall("Bash", "turn", "different")); got != "{}" {
		t.Fatal("different session", got)
	}
}

func TestLongTurnRetiresOnlyStopsOlderThanPreviousCheckpoint(t *testing.T) {
	n := hintNow(t)
	s, h := hintSetup(t, "", false)
	hook := func(turn string) string { return s.longTurnHint(hintCall("Bash", turn, n.String())) }
	stop := func(id string) { h.long.queuedP0("s1", []bus.Message{{Priority: "p0", ThreadID: id}}) }
	old := "thr_000000000000000000000001"
	renewed := "thr_000000000000000000000002"
	hook("short")
	stop(old)
	stop(renewed)
	*n = n.Add(time.Second)
	hook("short")
	*n = n.Add(time.Second)
	hook("short2")
	*n = n.Add(time.Second)
	stop(renewed)
	hook("short2")
	*n = n.Add(time.Second)
	stop(renewed)
	hook("long")
	*n = n.Add(longTurnMinimum)
	got := hook("long")
	if strings.Contains(got, old) || !strings.Contains(got, renewed) {
		t.Fatal(got)
	}
}

// `codex queue` said it failed, but Codex has the P0. The check that finds
// it there is the only one that can keep its pointer.
func TestLongTurnPointsToAStopFoundInTheQueueAfterAFailure(t *testing.T) {
	t.Setenv("BIRDIE_CODEX_LONG_TURN", "1")
	t.Setenv("BIRDIE_CODEX_PAIR", "")
	c := newCodexChat(t, HostOptions{})
	c.h.Observe(json.RawMessage(`{"threadId":"desk"}`))
	hook := func(call string) string {
		p := hintCall("Bash", "turn", call)
		p.Meta = json.RawMessage(`{"threadId":"desk"}`)
		p.Arguments, _ = json.Marshal(hintEvent{Session: "desk", Tool: "Bash", Turn: "turn", Call: call})
		return c.s.longTurnHint(p)
	}
	hook("start")
	c.advance(longTurnMinimum)
	c.s.syncSession(t.Context(), c.h)
	c.set("uncertain", true)
	c.listing()
	m := c.send("p0", "stop")
	c.poll()
	if got := hook("unknown"); got != "{}" {
		t.Fatal("pointer before Codex is known to have it", got)
	}
	c.listing("something else", c.frames()[0])
	c.advance(4 * time.Second)
	c.poll()
	c.want(m, bus.StatusDelivered)
	if got := hook("found"); !strings.Contains(got, m.ThreadID) || !strings.Contains(got, "get_thread") {
		t.Fatal("no pointer to the queued P0", got)
	}
	if got := hook("again"); got != "{}" {
		t.Fatal("repeated pointer", got)
	}
}
