package mcpserver_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestTheAgentToolDescribesWarmColdAndStoppedSessions(t *testing.T) {
	s, cursor := setup(t, false)
	ctx := context.Background()
	now := time.Now()
	for id, active := range map[string]time.Time{"warm": now, "cold": now.Add(-3 * time.Hour), "stopped": now} {
		if _, err := cursor.ReportSession(ctx, id, bus.SessionInput{ActiveAt: active, Tier: bus.TierPush}); err != nil {
			t.Fatal(err)
		}
	}
	toolJSON(t, s.call("tools/call", map[string]any{"name": "send_message", "arguments": map[string]any{"to": "cursor/stopped", "content": "update"}}))
	if err := cursor.EndSession(ctx, "stopped"); err != nil {
		t.Fatal(err)
	}

	got := toolJSON(t, s.call("tools/call", map[string]any{"name": "list_agents", "arguments": map[string]any{"full": true}}))
	for _, item := range got["agents"].([]any) {
		a := item.(map[string]any)
		if a["name"] != "cursor" {
			continue
		}
		sessions := map[string]map[string]any{}
		for _, item := range a["sessions"].([]any) {
			s := item.(map[string]any)
			sessions[s["id"].(string)] = s
		}
		for id, want := range map[string]string{"warm": "warm", "cold": "cold (idle 3 h)", "stopped": "not running; 1 held, delivered when it comes back"} {
			if desc, _ := sessions[id]["delivery_note"].(string); !strings.Contains(desc, want) {
				t.Errorf("%s: want %q, got %v", id, want, sessions[id])
			}
		}
		return
	}
	t.Fatal("cursor missing from list_agents")
}

func TestTheSendToolReturnsTheDeliveryCost(t *testing.T) {
	s, cursor := setup(t, false)
	if _, err := cursor.ReportSession(context.Background(), "desk", bus.SessionInput{Tier: bus.TierPush}); err != nil {
		t.Fatal(err)
	}
	got := toolJSON(t, s.call("tools/call", map[string]any{"name": "send_message", "arguments": map[string]any{"to": "cursor/desk", "content": "update"}}))
	if got["cost"] != "warm" {
		t.Fatalf("send_message = %v", got)
	}
}

func TestTheAgentToolSaysInFewWordsWhenToUseIt(t *testing.T) {
	s, _ := setup(t, false)
	tools := s.call("tools/list", map[string]any{})["tools"].([]any)
	if len(tools) != 11 {
		t.Fatalf("got %d tools", len(tools))
	}
	descriptions := map[string]string{}
	for _, item := range tools {
		tool := item.(map[string]any)
		descriptions[tool["name"].(string)] = tool["description"].(string)
	}
	// 343 characters is what it had when it explained its JSON.
	if desc := descriptions["list_agents"]; !strings.Contains(desc, "before you write to somebody") || !strings.Contains(desc, "introduce") || len(desc) > 343 {
		t.Errorf("list_agents description, %d characters = %q", len(desc), desc)
	}
	// Claude Code doesn't tell birdie that a subagent makes a call.
	if desc := descriptions["introduce"]; !strings.Contains(desc, "a subagent must not call it") {
		t.Errorf("introduce description = %q", desc)
	}
}
