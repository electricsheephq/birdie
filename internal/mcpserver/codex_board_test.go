package mcpserver

import (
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
			if text, isErr := c.call(own, toolCall("board", `"job":1`, fromSubagent)); isErr || !strings.Contains(text, "half way") {
				t.Fatal(text)
			}
			// A call that names no chat isn't signed with the last one's.
			if text, isErr := c.call(own, toolCall("board_post", `"job":1,"text":"whose?"`, `"_meta":{}`)); !isErr || !strings.Contains(text, "Waiting for Codex") {
				t.Fatal(text)
			}
			if h.thread != "" {
				t.Fatal("posting bound the subagent's bridge")
			}
		})
	}
}
