package mcpserver

import (
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestAMessageForInformationDoesNotAskForAnAnswer(t *testing.T) {
	long := strings.Repeat("x", maxPushBytes+1)
	for _, tc := range []struct {
		name string
		m    bus.Message
		asks bool
	}{
		{"fyi", bus.Message{Content: "merged", Meta: map[string]string{"kind": "fyi"}}, false},
		{"status", bus.Message{Content: "running", Meta: map[string]string{"kind": "status", "state": "running"}}, false},
		{"long fyi", bus.Message{Content: long, Meta: map[string]string{"kind": "fyi"}}, false},
		{"question", bus.Message{Content: "which branch?", Meta: map[string]string{"kind": "question"}}, true},
		{"long question", bus.Message{Content: long, Meta: map[string]string{"kind": "question"}}, true},
		{"no kind", bus.Message{Content: "hello"}, true},
		{"questions marked fyi", bus.Message{Content: bus.ClarifyMarker + " 1. Which?", Meta: map[string]string{"kind": "fyi"}}, true},
		{"deadline marked fyi", bus.Message{Content: "merging at 18:00", Meta: map[string]string{"kind": "fyi", "proceed_at": "2030-07-10T18:00:00Z"}}, true},
	} {
		tc.m.ID, tc.m.ThreadID, tc.m.From = "msg_1", "thr_1", "peer"
		text := PushText(tc.m)
		asks := strings.Contains(text, "Answer with the birdie send_message tool") || strings.Contains(text, "Answer them with the birdie send_message tool") || strings.Contains(text, "and answer with send_message")
		if asks != tc.asks {
			t.Errorf("%s: asks for an answer = %v, want %v:\n%.200s", tc.name, asks, tc.asks, text[max(0, len(text)-500):])
		}
		if says := strings.Contains(text, noReplyNeeded); says == tc.asks {
			t.Errorf("%s: says no reply is needed = %v, want %v", tc.name, says, !tc.asks)
		}
		if !strings.Contains(text, `in_reply_to "msg_1"`) {
			t.Errorf("%s: doesn't say how to reply", tc.name)
		}
	}
	if text := MessageText(bus.Message{ID: "msg_1", From: "peer", Content: "x", Meta: map[string]string{"kind": "fyi"}}); !strings.Contains(text, "not your user") {
		t.Errorf("an fyi lost the warning that its sender is not the user: %s", text)
	}
}
