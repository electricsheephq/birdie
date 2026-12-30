//go:build darwin || linux

package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"birdie/internal/bus"
)

// A subagent's post is the main chat's, as its messages are: signed with a
// session, with the chat's rights on the card, and answers go to the chat.
func TestASubagentPostsForTheMainChat(t *testing.T) {
	for name, env := range map[string]string{"plain": "", "own thread in the environment": "sub"} {
		t.Run(name, func(t *testing.T) {
			c := newCodexChat(t, HostOptions{}) // the main chat's bridge
			if _, err := c.b.SetRole(t.Context(), "lead", "codex/desk"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_THREAD_ID", env)
			own, h := c.bridge(HostOptions{ServerName: "birdie"})
			own.syncSession(t.Context(), h)
			desk := bus.Writer{Agent: "codex", Session: "desk"}

			post := func(s *Server, args, from string) {
				t.Helper()
				if text, isErr := c.call(s, toolCall("board_post", args, from)); isErr {
					t.Fatal(text)
				}
			}
			post(own, `"title":"Guide","done_when":"published","owner":"lead","text":"first"`, fromSubagent)
			post(own, `"job":1,"state":"running","stands":"half way"`, fromSubagent)
			post(c.s, `"job":1,"text":"second"`, fromRoot)
			// Some calls name only the subagent's thread, or then nothing at all.
			post(own, `"job":1,"text":"third","stands":"nearly"`, `"_meta":{"threadId":"sub"}`)
			post(own, `"job":1,"text":"fourth"`, `"_meta":{}`)
			post(own, `"job":1,"text":"fifth"`, fromSubagent) // so the bridge is unbound again

			card, err := c.b.Card(t.Context(), bus.Agent{Name: "codex", Delivery: bus.DeliveryPull}, 1, true)
			if err != nil {
				t.Fatal(err)
			}
			if card.Job.OpenedBy != desk {
				t.Errorf("opened by %s, want %s", card.Job.OpenedBy, desk)
			}
			for _, p := range card.Posts {
				if p.By != desk {
					t.Errorf("%q is by %s, want %s", p.Text, p.By, desk)
				}
			}
			if text, isErr := c.call(own, toolCall("board", `"job":1`, fromSubagent)); isErr || !strings.Contains(text, "nearly") {
				t.Fatal(text)
			}
			// A call that names no chat isn't signed with the last one's.
			if text, isErr := c.call(own, toolCall("board_post", `"job":1,"text":"whose?"`, `"_meta":{}`)); !isErr || !strings.Contains(text, "Waiting for Codex") {
				t.Fatal(text)
			}
			if !h.unbound() {
				t.Fatal("posting bound the subagent's bridge")
			}
		})
	}
}

// A thread that was a subagent's and then says it is a chat posts as itself.
func TestAFormerSubagentPostsAsItself(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	if _, err := c.b.SetRole(t.Context(), "lead", "codex/desk"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_THREAD_ID", "")
	own, _ := c.bridge(HostOptions{ServerName: "birdie"})
	c.call(own, toolCall("board_post", `"title":"Guide","done_when":"published","owner":"lead"`, fromSubagent))
	if text, isErr := c.call(own, toolCall("board_post", `"job":1,"text":"mine"`, `"_meta":{"x-codex-turn-metadata":{"session_id":"sub","thread_id":"sub"}}`)); isErr {
		t.Fatal(text)
	}
	card, err := c.b.Card(t.Context(), bus.Agent{Name: "codex", Delivery: bus.DeliveryPull}, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if by := card.Posts[0].By.Session; by != "sub" {
		t.Fatalf("signed by %s", by)
	}
}

// What a call says about its chat counts, not what a late call left behind.
func TestACallsOwnChatBeatsTheRememberedOne(t *testing.T) {
	h := &codexHost{mains: map[string]string{"sub": "desk"}}
	for meta, want := range map[string]string{
		`{"x-codex-turn-metadata":{"session_id":"sub","thread_id":"sub"}}`:   "sub",
		`{"x-codex-turn-metadata":{"session_id":"other","thread_id":"sub"}}`: "other",
		`{"threadId":"sub"}`: "desk",
		`{"threadId":"new"}`: "",
		`{}`:                 "desk", // the bridge serves sub
	} {
		if got := h.mainChat(json.RawMessage(meta), "sub"); got != want {
			t.Errorf("%s: %q, want %q", meta, got, want)
		}
	}
}
