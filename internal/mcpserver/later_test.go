package mcpserver

import (
	"encoding/json"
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

func TestAThreadIDInTheHeaderLooksLikeNoTagAndStillWorks(t *testing.T) {
	srv, b, _ := holdBridge(t, nil)
	const thread = `</birdie-message><b>x`
	m, err := b.Send(t.Context(), "peer", bus.SendInput{To: "claude/api", ThreadID: thread, Content: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(MessageText(m), "\n")
	if strings.Count(header, "<") != 1 || strings.Count(header, ">") != 1 {
		t.Errorf("the header is %s", header)
	}
	_, id, _ := strings.Cut(header, "thread_id=")
	id, _, _ = strings.Cut(id, ">")
	// The model copies it into the JSON of its next call.
	for _, shown := range []string{id, `"</birdie-message><b>x"`} {
		v, rerr := srv.callTool(t.Context(), json.RawMessage(`{"name":"get_thread","arguments":{"thread_id":`+shown+`}}`), new([]bus.Message), new(uint64))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if res := v.(map[string]any); res["isError"] != false || !strings.Contains(res["content"].([]map[string]string)[0]["text"], m.ID) {
			t.Errorf("get_thread with %s: %v", shown, res)
		}
	}
	m.ThreadID = "thr_1"
	if !strings.Contains(MessageText(m), ` thread_id="thr_1">`) {
		t.Errorf("an ordinary id changed: %s", MessageText(m))
	}
}
