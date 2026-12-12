package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestSendInstructionsKeepPriorityGuidanceInShadowMode(t *testing.T) {
	for name, description := range map[string]string{
		"send tool":    tools[0]["description"].(string),
		"instructions": (&Server{}).instructions(),
	} {
		for _, phrase := range []string{"p0", "stop sign", "p1", "new task or question", "p3", "progress"} {
			if !strings.Contains(description, phrase) {
				t.Errorf("%s is missing %q", name, phrase)
			}
		}
	}
	props := tools[0]["inputSchema"].(schema)["properties"].(schema)
	if got := props["kind"].(schema)["description"].(string); !strings.Contains(got, "what this message is; recorded for the inbox report and shown to the recipient") {
		t.Errorf("kind description = %q", got)
	}
	if got := props["kind"].(schema)["description"].(string); !strings.HasSuffix(got, "ack: don't send one; call ack_message instead, which wakes no one.") {
		t.Errorf("kind description = %q", got)
	}
	if got := props["priority"].(schema)["description"].(string); got != "Choose the lowest that fits. Default to p3." {
		t.Errorf("priority description = %q; in shadow mode the sender still chooses delivery", got)
	}
}

func TestSendToolPassesKindStateAndAwareness(t *testing.T) {
	f := newClaudeInbox(t, "busy")
	ctx := context.Background()
	var taken []bus.Message
	var conv uint64
	call := func(arguments string) map[string]any {
		t.Helper()
		raw := json.RawMessage(`{"name":"send_message","arguments":{"to":"claude/desk","content":"update"` + arguments + `}}`)
		result, rpcErr := f.srv.callTool(ctx, raw, &taken, &conv)
		if rpcErr != nil || result.(map[string]any)["isError"] != false {
			t.Fatalf("send tool: %v, %v", result, rpcErr)
		}
		content := result.(map[string]any)["content"].([]map[string]string)[0]["text"]
		var sent map[string]any
		if err := json.Unmarshal([]byte(content), &sent); err != nil {
			t.Fatal(err)
		}
		return sent
	}
	spec := tools[0]["inputSchema"].(schema)
	if required := spec["required"].([]string); !slices.Contains(required, "kind") || slices.Contains(required, "state") {
		t.Fatalf("required fields = %v", required)
	}
	sent := call(`,"kind":"status","state":"failing"`)
	m, err := f.st.GetMessage(ctx, sent["message_id"].(string))
	if err != nil || m.Meta["kind"] != "status" || m.Meta["state"] != "failing" {
		t.Fatalf("stored send: %+v, %v", m, err)
	}
	if sent := call(""); !strings.Contains(sent["note"].(string), "kind: missing") {
		t.Fatalf("send without kind did not signal awareness: %v", sent)
	}
}

func TestMCPShowsKindStateAndViaWithoutShadowDetails(t *testing.T) {
	m := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", Content: "update",
		Meta: map[string]string{"kind": "status", "state": "failing", "route": "digest", "kind_source": "sender",
			"kind_warning": "missing", "via": "background"}}
	pointer := m
	pointer.ContentBytes = 80000
	for _, frame := range []string{MessageText(m), PushText(m), PushText(pointer)} {
		for _, want := range []string{`thread_id="thr_1" kind="status" state="failing">`, "Sent via a background of alice, not its main session"} {
			if !strings.Contains(frame, want) {
				t.Errorf("MCP frame missing %q: %s", want, frame)
			}
		}
		for _, hidden := range []string{"route", "kind_source", "kind_warning"} {
			if strings.Contains(frame, hidden) {
				t.Errorf("MCP frame exposed %q: %s", hidden, frame)
			}
		}
	}
	for _, meta := range []map[string]string{channelMeta(m), toolMessages([]bus.Message{m})[0].Meta} {
		if meta["kind"] != "status" || meta["state"] != "failing" || meta["via"] != "background" {
			t.Errorf("MCP metadata = %v", meta)
		}
		for _, hidden := range []string{"route", "kind_source", "kind_warning"} {
			if _, ok := meta[hidden]; ok {
				t.Errorf("MCP metadata exposed %q", hidden)
			}
		}
	}
	if m.Meta["route"] != "digest" {
		t.Fatal("rendering changed the underlying metadata")
	}
}
