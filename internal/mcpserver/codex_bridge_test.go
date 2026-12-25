//go:build darwin || linux

package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
			m := c.send("p1", "result")
			for _, call := range []string{
				toolCall("register_session", "", fromSubagent),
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
			if c.live(procID()) || c.live("sub") {
				t.Fatal("the stand-in session still takes mail")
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
			own.endSession()
			if !c.live("desk") {
				t.Fatal("the second bridge ended the root chat")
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
