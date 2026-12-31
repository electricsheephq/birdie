package mcpserver

import (
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestTheOfferToSleepMakesTheTextUnderALetterNoLonger(t *testing.T) {
	for name, m := range map[string]bus.Message{
		"new":         {},
		"answer":      {InReplyTo: "msg_0"},
		"question":    {Content: bus.ClarifyMarker + " 1. Which?"},
		"information": {Meta: map[string]string{"kind": "fyi"}},
	} {
		m.ID, m.ThreadID, m.From, m.To = "msg_1", "thr_1", "alice", "claude"
		if m.Content == "" {
			m.Content = "hello"
		}
		_, before, _ := strings.Cut(MessageText(m), "</birdie-message>\n")
		m.Later = true
		_, after, _ := strings.Cut(MessageText(m), "</birdie-message>\n")
		if !strings.HasSuffix(after, "\nNot what you're on? later(message_id)") || len(after) > len(before) {
			t.Errorf("%s: %d, then %d", name, len(before), len(after))
		}
		// A digest's line leaves no room, so it stays as it is.
		m.Later, m.Digest, m.Meta = false, true, map[string]string{"kind": "fyi"}
		plain := MessageText(m)
		if m.Later = true; name != "question" && MessageText(m) != plain {
			t.Errorf("%s in a digest: %s", name, MessageText(m))
		}
		t.Logf("%s\nBEFORE (%d) %s\nAFTER (%d) %s", name, len(before), before, len(after), after)
	}
}
