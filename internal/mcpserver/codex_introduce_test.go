//go:build darwin || linux

package mcpserver

import (
	"strings"
	"testing"
)

// The call is refused before it can bind the bridge to the subagent, which
// would end the main chat's session.
func TestASubagentCantIntroduceTheMainChat(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	t.Setenv("CODEX_THREAD_ID", "")
	own, h := c.bridge(HostOptions{ServerName: "birdie"})
	c.call(own, toolCall("list_sent", "", fromSubagent))
	c.call(c.s, toolCall("list_sent", "", fromSubagent))
	for _, from := range []struct {
		s    *Server
		meta string
	}{{c.s, fromSubagent}, {c.s, `"_meta":{"threadId":"sub"}`}, {own, fromSubagent}, {own, `"_meta":{"threadId":"sub"}`}, {own, `"_meta":{}`}} {
		if text, isErr := c.call(from.s, toolCall("introduce", `"about":"helps"`, from.meta)); !isErr || !strings.Contains(text, "Only the main chat") {
			t.Errorf("%s: %s", from.meta, text)
		}
	}
	s, err := c.st.GetSession(t.Context(), "codex", "desk")
	if err != nil || s.About != "" || !s.EndedAt.IsZero() || c.s.c.Session() != "desk" || !h.unbound() {
		t.Errorf("the main chat is %+v, %v; its bridge serves %q", s, err, c.s.c.Session())
	}
	if text, isErr := c.call(c.s, toolCall("introduce", `"about":"builds","name":"builder"`, fromRoot)); isErr || !strings.Contains(text, "builder · says of itself: `builds`") {
		t.Error(text)
	}
}

// A Codex bridge can come to serve another chat, which isn't for the same thing.
func TestAnotherCodexChatDoesNotTakeOverTheIntroduction(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	if text, isErr := c.call(c.s, toolCall("introduce", `"about":"builds"`, fromRoot)); isErr {
		t.Fatal(text)
	}
	c.h.mu.Lock()
	c.h.thread = "another"
	c.h.mu.Unlock()
	c.s.syncSession(t.Context(), c.h)
	if s, err := c.st.GetSession(t.Context(), "codex", "another"); err != nil || s.About != "" {
		t.Errorf("the other chat says %q, %v", s.About, err)
	}
}
