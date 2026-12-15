package mcpserver

import (
	"encoding/json"
	"io"
	"log"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestDecisionFormBadgePrecedesContentAndKeepsPointerIntact(t *testing.T) {
	const badge = "form: block 1,780 chars · TARGET not pinned"
	m := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", Content: "memo text",
		Meta: map[string]string{"form": "lint", "form_lint": "block_chars=1780,target_pin", "form_missing": "IGNORED"}}
	for _, frame := range []string{MessageText(m), PushText(m)} {
		if !strings.Contains(frame, ">\n"+badge+"\nmemo text") || strings.Count(frame, badge) != 1 {
			t.Errorf("MCP badge: %s", frame)
		}
	}

	pointer := m
	pointer.ContentBytes = maxPushBytes + 1
	shown := PushText(pointer)
	pointer.Meta = nil
	if want := badge + "\n" + PushText(pointer); shown != want {
		t.Errorf("pointer changed: %q, want %q", shown, want)
	}

	rendered := toolMessages([]bus.Message{m})[0]
	if rendered.FormBadge != badge || rendered.Content != m.Content {
		t.Errorf("tool message: %+v", rendered)
	}
	for _, meta := range []map[string]string{channelMeta(m), rendered.Meta} {
		for _, key := range []string{"form", "form_lint", "form_missing"} {
			if _, found := meta[key]; found {
				t.Errorf("%s exposed: %v", key, meta)
			}
		}
	}
	m.Meta["form"] = "incomplete"
	m.Meta["form_missing"] = "TARGET,UNDO"
	if got := MessageText(m); !strings.Contains(got, "form: missing or invalid TARGET, UNDO · block 1,780 chars · TARGET not pinned\nmemo text") {
		t.Errorf("incomplete badge: %q", got)
	}
	for _, meta := range []map[string]string{nil, {"form": "ok", "form_lint": "target_pin"}} {
		m.Meta = meta
		if strings.Contains(MessageText(m), "form:") || strings.Contains(PushText(m), "form:") || toolMessages([]bus.Message{m})[0].FormBadge != "" {
			t.Errorf("unexpected badge for %v", meta)
		}
	}
}

func TestDecisionSendToolDisplaysTheSchemaCueAndWarnNote(t *testing.T) {
	props := tools[0]["inputSchema"].(schema)["properties"].(schema)
	desc := props["kind"].(schema)["description"].(string)
	const cue = "decision: you need the recipient to decide. To an owner, it must start with the decision block (skill decision-memo), or birdie returns it unsent."
	if !strings.Contains(desc, cue) {
		t.Fatalf("decision cue: %q", desc)
	}
	f := newClaudeInbox(t, "busy")
	ctx := t.Context()
	if err := f.st.SetState(ctx, bus.DecisionFormKey, `{"owners":["claude"]}`); err != nil {
		t.Fatal(err)
	}
	var taken []bus.Message
	var conv uint64
	sender := New(f.sender["alice"], "alice", "test", false, log.New(io.Discard, "", 0))
	raw := json.RawMessage(`{"name":"send_message","arguments":{"to":"claude/desk","content":"approve","kind":"decision"}}`)
	reply, rpcErr := sender.callTool(ctx, raw, &taken, &conv)
	if rpcErr != nil || reply.(map[string]any)["isError"] != false {
		t.Fatalf("decision send: %v, %v", reply, rpcErr)
	}
	content := reply.(map[string]any)["content"].([]map[string]string)[0]["text"]
	var sent struct{ Note string }
	if err := json.Unmarshal([]byte(content), &sent); err != nil || !strings.Contains(sent.Note, "Sent, but in enforce mode this would be refused:") {
		t.Fatalf("tool reply: %s, %v", content, err)
	}
}
