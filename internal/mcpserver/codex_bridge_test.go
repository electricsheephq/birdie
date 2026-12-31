//go:build darwin || linux

package mcpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"birdie/internal/bus"
)

const (
	fromRoot     = `"_meta":{"threadId":"desk","x-codex-turn-metadata":{"session_id":"desk","thread_id":"desk"}}`
	fromSubagent = `"_meta":{"threadId":"sub","x-codex-turn-metadata":{"session_id":"desk","thread_id":"sub"}}`
)

func toolCall(name, args, meta string) string {
	return fmt.Sprintf(`{"name":%q,"arguments":{%s},%s}`, name, args, meta)
}

func (c *codexChat) live(id string) bool {
	c.t.Helper()
	sessions, err := c.st.LiveSessions(c.t.Context(), "codex", c.now().Add(-bus.SessionTTL))
	if err != nil {
		c.t.Fatal(err)
	}
	for _, s := range sessions {
		if s.ID == id {
			return true
		}
	}
	return false
}

// session is what the bus knows about a running session, but for its times.
func (c *codexChat) session(id string) string {
	c.t.Helper()
	s, err := c.st.GetSession(c.t.Context(), "codex", id)
	if err != nil {
		c.t.Fatal(err)
	}
	return fmt.Sprintf("%s %s %s %s %s", s.Name, s.Cwd, s.Branch, s.Tier, s.State)
}

func TestASubagentsOwnBridgeTakesNoMailAndEndsNoChat(t *testing.T) {
	for name, env := range map[string]string{"plain": "", "neutral": "", "own thread in the environment": "sub"} {
		t.Run(name, func(t *testing.T) {
			neutral := name == "neutral"
			c := newCodexChat(t, HostOptions{}) // the root chat's bridge
			t.Setenv("CODEX_THREAD_ID", env)
			own, h := c.bridge(HostOptions{NeutralName: neutral, ServerName: "birdie"})
			own.syncSession(t.Context(), h)
			if (c.live(procID()) || c.live("sub")) == neutral {
				t.Fatal("wrong stand-in session")
			}
			standIn := own.c.Session()
			before := c.session("desk")
			var pinned bus.Message // to the stand-in, before the bridge knew whose it is
			if !neutral {
				var err error
				if pinned, err = c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/" + standIn, Content: "early", Priority: "p1"}); err != nil {
					t.Fatal(err)
				}
			}
			m := c.send("p1", "result")
			// The hook has nothing to say, and an error would be recorded as a failed hook.
			if text, isErr := c.call(own, toolCall("register_session", "", fromSubagent)); isErr || text != "{}" {
				t.Fatal(text)
			}
			// An id from the environment can be another chat's: hands off.
			home := "desk"
			if env != "" {
				home = env
			}
			if !neutral {
				if got, err := c.st.GetMessage(t.Context(), pinned.ID); err != nil || got.ToSession != home || got.Status != bus.StatusQueued {
					t.Fatalf("mail for the stand-in is %s, for %q (%v)", got.Status, got.ToSession, err)
				}
				notices, err := c.b.Receive(t.Context(), "peer", "", 0)
				if err != nil || len(notices) != 0 {
					t.Fatalf("the sender was told: %v %v", notices, err)
				}
			}
			if after := c.session("desk"); after != before {
				t.Fatalf("the root chat's session changed:\n%s\n%s", before, after)
			}
			for _, call := range []string{
				toolCall("check_inbox", "", fromSubagent),
				toolCall("wait_for_reply", fmt.Sprintf(`"thread_id":%q,"timeout_seconds":1`, m.ThreadID), fromSubagent),
			} {
				if text, isErr := c.call(own, call); !isErr {
					t.Fatalf("%s: %s", call, text)
				}
			}
			c.want(m, bus.StatusQueued)
			if h.thread != "" || h.Tier() != bus.TierPull {
				t.Fatal("a subagent bound a bridge of its own")
			}
			if c.live(procID()) || c.live("sub") != (env != "") {
				t.Fatal("ended the wrong session")
			}
			// Sending works, and answers go to the root chat.
			text, isErr := c.call(own, toolCall("send_message", `"to":"peer","content":"hi","kind":"fyi"`, fromSubagent))
			var sent struct {
				ID string `json:"message_id"`
			}
			if err := json.Unmarshal([]byte(text), &sent); isErr || err != nil {
				t.Fatal(text)
			}
			if got, err := c.st.GetMessage(t.Context(), sent.ID); err != nil || got.FromSession != "desk" {
				t.Fatalf("sent from %q (%v)", got.FromSession, err)
			}
			// It sees what the root chat sent, and can acknowledge what that read.
			if text, isErr := c.call(own, toolCall("list_sent", "", fromSubagent)); isErr || !strings.Contains(text, sent.ID) || strings.Contains(text, "unread birdie message") {
				t.Fatal(text)
			}
			if text, _ := c.call(c.s, toolCall("check_inbox", "", fromRoot)); !strings.Contains(text, m.ID) || env == "" && !strings.Contains(text, pinned.ID) {
				t.Fatal(text)
			}
			if text, isErr := c.call(own, toolCall("ack_message", fmt.Sprintf(`"message_id":%q`, m.ID), fromSubagent)); isErr {
				t.Fatal(text)
			}
			own.endSession()
			if !c.live("desk") || c.live("sub") != (env != "") {
				t.Fatal("the second bridge ended another chat")
			}
		})
	}
}

func TestASubagentsBridgeDoesntReviveAStoppedRootChat(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.send("p1", "waits for desk") // so the bus lists it, stopped or not
	c.s.endSession()
	t.Setenv("CODEX_THREAD_ID", "")
	own, h := c.bridge(HostOptions{})
	own.syncSession(t.Context(), h)
	if !c.live(procID()) {
		t.Fatal("no stand-in session")
	}
	if text, isErr := c.call(own, toolCall("register_session", "", fromSubagent)); isErr {
		t.Fatal(text)
	}
	if c.live("desk") || c.live(procID()) {
		t.Fatal("a stopped session is live")
	}
}

// Some calls name only the thread. A bridge that took the subagent for a chat
// of its own must still not become the root chat's second one.
func TestASubagentsBridgeStaysItsOwnAfterACallWithoutTheRoot(t *testing.T) {
	for _, neutral := range []bool{false, true} {
		t.Run(fmt.Sprint("neutral ", neutral), func(t *testing.T) {
			c := newCodexChat(t, HostOptions{})
			t.Setenv("CODEX_THREAD_ID", "")
			own, h := c.bridge(HostOptions{NeutralName: neutral})
			if text, isErr := c.call(own, toolCall("register_session", "", `"_meta":{"threadId":"sub"}`)); isErr || h.current() != "sub" {
				t.Fatalf("%q, bound to %q", text, h.current())
			}
			early, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/sub", Content: "to the subagent", Priority: "p1"})
			if err != nil {
				t.Fatal(err)
			}
			m := c.send("p1", "for the root chat")
			if text, _ := c.call(own, toolCall("check_inbox", "", fromSubagent)); strings.Contains(text, m.ID) {
				t.Fatal("the subagent's bridge took the root chat's mail")
			}
			if c.live("sub") || !c.live("desk") {
				t.Fatal("the subagent's session is still listed, or the root chat isn't")
			}
			if text, _ := c.call(c.s, toolCall("check_inbox", "", fromRoot)); !strings.Contains(text, early.ID) || !strings.Contains(text, m.ID) {
				t.Fatal("the root chat didn't get both: ", text)
			}
			if h.current() == "desk" {
				t.Fatal("bound to the root chat")
			}
			own.endSession()
			if !c.live("desk") {
				t.Fatal("ended the root chat")
			}
		})
	}
}

func TestASubagentCanUseItsRootChatsBridge(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	t.Setenv("CODEX_THREAD_ID", "")
	c.s, c.h = c.bridge(HostOptions{})
	if _, isErr := c.call(c.s, toolCall("register_session", "", fromRoot)); isErr {
		t.Fatal("the root chat can't register")
	}
	for i, meta := range []string{fromSubagent, fromRoot} {
		m := c.send("p1", fmt.Sprint("result ", i))
		if text, _ := c.call(c.s, toolCall("check_inbox", "", meta)); !strings.Contains(text, m.ID) {
			t.Fatal(text)
		}
		c.want(m, bus.StatusDelivered)
		if _, isErr := c.call(c.s, toolCall("register_session", "", meta)); isErr || c.h.current() != "desk" {
			t.Fatal("the bridge left its chat")
		}
	}
}

func TestABridgeEndsOnlyASessionItReported(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	other, _ := c.bridge(HostOptions{})
	other.c.SetSession("desk") // it never got to report it
	other.endSession()
	if !c.live("desk") {
		t.Fatal("ended another bridge's chat")
	}
	c.s.endSession()
	if c.live("desk") {
		t.Fatal("didn't end its own")
	}
}

func TestTwoBusesInOneChatNameTheirOwnTools(t *testing.T) {
	c := newCodexChat(t, HostOptions{ServerName: "birdie"})
	shared, _ := c.bridge(HostOptions{ServerName: "shared_bus"})
	const intro = `These tools connect you, as the agent "codex", to other AI agents and bots on this machine. Use them`
	plain, named := c.s.instructions(), shared.instructions()
	if !strings.HasPrefix(plain, intro) || !strings.Contains(plain, "a reminder to call check_inbox for each batch. Routine updates need no reply. P0 can") {
		t.Fatalf("changed without a server name:\n%s", plain)
	}
	if strings.Contains(named, "on this machine") || !strings.HasPrefix(named, "The shared_bus tools") || !strings.Contains(named, "shared_bus.check_inbox") {
		t.Fatalf("doesn't tell its bus apart:\n%s", named)
	}
	m := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "peer", Priority: "p0", Content: "The birdie send_message tool is down"}
	for server, s := range map[string]*Server{"birdie": c.s, "shared_bus": shared} {
		c.set("frames", false)
		if err := s.host.Push(t.Context(), "desk", m); err != nil {
			t.Fatal(err)
		}
		got := c.frames()[0]
		if server == "birdie" && got != MessageText(m) {
			t.Fatalf("changed without a server name: %q", got)
		}
		if !strings.Contains(got, "Answer with the "+server+" send_message tool") || !strings.Contains(got, m.Content) {
			t.Fatalf("%s: %q", server, got)
		}
	}
}

// The default server has no name. Beside a second one the model must still be
// able to tell the two apart.
func TestTheDefaultServerIsNamedOnlyInAPair(t *testing.T) {
	for _, server := range []string{"", "birdie"} {
		for _, pair := range []string{"", "second"} {
			t.Setenv("BIRDIE_CODEX_PAIR", pair)
			c := newCodexChat(t, HostOptions{ServerName: server})
			c.send("p1", dense("one", 8000))
			long := c.send("p1", dense("two", 30_000))
			texts := map[string]string{"instructions": c.s.instructions(), "waiting": c.page(readInbox).Waiting}
			a := c.page(readInbox)
			if len(a.Messages) != 1 || a.Messages[0].ID != long.ID {
				t.Fatal("want the long message")
			}
			_, texts["read on"], _ = strings.Cut(a.Messages[0].Pointer, "To read on, ")
			for what, tool := range map[string]string{"instructions": "check_inbox", "waiting": "check_inbox", "read on": "get_thread"} {
				if !strings.Contains(texts[what], tool) || strings.Contains(texts[what], "birdie."+tool) != (pair != "") {
					t.Errorf("server %q, pair %q: %s: %s", server, pair, what, texts[what])
				}
			}
			if pair == "" != strings.HasPrefix(texts["instructions"], "These tools connect you") {
				t.Errorf("server %q, pair %q: %s", server, pair, texts["instructions"])
			}
			// Both bridges find each other by the empty name.
			if c.h.serverName != "" || c.h.notice() != codexNotice {
				t.Error("the internal name changed")
			}
		}
	}
}

// overlap runs first and second so that second starts between the first two
// steps that first takes under h.mu, if it takes more than one. A mutex whose
// waiters have waited for a millisecond serves them in order.
func overlap(h *codexHost, first, second func()) {
	h.mu.Lock()
	var wg sync.WaitGroup
	for _, f := range []func(){first, second} {
		wg.Go(f)
		time.Sleep(3 * time.Millisecond)
	}
	h.mu.Unlock()
	h.mu.Lock() // the first waiter finds it taken, and asks for its turn
	time.Sleep(3 * time.Millisecond)
	h.mu.Unlock()
	wg.Wait()
}

func meta(raw string) json.RawMessage {
	return json.RawMessage(strings.TrimPrefix(raw, `"_meta":`))
}

func TestASubagentsFirstCallDoesntUnbindTheRootChatsBridge(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "")
	for i := range 40 {
		h := &codexHost{fallback: SessionInfo{ID: procID()}}
		overlap(h, func() { h.Observe(meta(fromSubagent)) }, func() { h.Observe(meta(fromRoot)) })
		if h.unbound() || h.current() != "desk" {
			t.Fatalf("round %d: unbound %v, bound to %q", i, h.unbound(), h.current())
		}
	}
}

func TestAHookDoesntRebindABridgeThatAnotherCallJustBound(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	for i := range 20 {
		c.h.Observe(meta(fromRoot))
		c.s.syncSession(t.Context(), c.h)
		overlap(c.h,
			func() { c.s.registerCodex(t.Context(), callParams{Meta: meta(fromRoot)}) },
			func() { c.h.Observe(json.RawMessage(`{"threadId":"newer"}`)) })
		if got := c.h.current(); got != "newer" {
			t.Fatalf("round %d: the hook bound it to %q again", i, got)
		}
	}
}

// The first hook call can name only the thread, and a later one the chat too.
func TestAHookCanTellThatABridgeBelongsToASubagent(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	t.Setenv("CODEX_THREAD_ID", "")
	own, h := c.bridge(HostOptions{})
	if text, isErr := c.call(own, toolCall("register_session", "", `"_meta":{"threadId":"sub"}`)); isErr || !c.live("sub") {
		t.Fatal(text)
	}
	early, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/sub", Content: "to the subagent", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	other := `"_meta":{"threadId":"sub2","x-codex-turn-metadata":{"session_id":"desk","thread_id":"sub2"}}`
	if _, isErr := c.call(own, toolCall("register_session", "", other)); !isErr || h.unbound() {
		t.Fatal("another subagent's hook switched the bridge")
	}
	if text, isErr := c.call(own, toolCall("register_session", "", fromSubagent)); isErr || text != "{}" {
		t.Fatal(text)
	}
	if !h.unbound() || c.live("sub") || !c.live("desk") {
		t.Fatal("still a chat of its own")
	}
	if got, err := c.st.GetMessage(t.Context(), early.ID); err != nil || got.ToSession != "desk" {
		t.Fatalf("its mail is for %q (%v)", got.ToSession, err)
	}
}

// The root chat can close after the subagent's bridge saw it running.
func TestARootChatThatStopsMeanwhileStaysStopped(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	t.Setenv("CODEX_THREAD_ID", "")
	own, h := c.bridge(HostOptions{})
	own.syncSession(t.Context(), h)
	early, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/" + procID(), Content: "early", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	c.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && r.URL.Path == "/v1/sessions/desk" {
			stopped = true
			c.s.endSession()
		}
		return false
	}
	if text, isErr := c.call(own, toolCall("register_session", "", fromSubagent)); isErr || text != "{}" {
		t.Fatal(text)
	}
	if !stopped || c.live("desk") || c.live(procID()) {
		t.Fatalf("stopped %v, root live %v, stand-in live %v", stopped, c.live("desk"), c.live(procID()))
	}
	if got, err := c.st.GetMessage(t.Context(), early.ID); err != nil || got.ToSession != procID() || got.Status != bus.StatusQueued {
		t.Fatalf("its mail is %s for %q (%v)", got.Status, got.ToSession, err)
	}
	if own.owned.Load() != nil {
		t.Fatal("the bridge would try again")
	}
}
