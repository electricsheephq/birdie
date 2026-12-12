package mcpserver

import (
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestAMessageForInformationDoesNotAskForAnAnswer(t *testing.T) {
	long := strings.Repeat("x", maxPushBytes+1)
	meta := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	const asks, quiet, neither = "asks", "quiet", "neither"
	for _, tc := range []struct {
		name string
		m    bus.Message
		want string
	}{
		{"fyi", bus.Message{Content: "merged", Meta: meta("kind", "fyi")}, quiet},
		{"p1 fyi", bus.Message{Content: "merged", Priority: "p1", Meta: meta("kind", "fyi")}, quiet},
		{"status", bus.Message{Content: "running", Meta: meta("kind", "status", "state", "running")}, quiet},
		{"long fyi", bus.Message{Content: long, Meta: meta("kind", "fyi")}, quiet},
		{"fyi shown as a pointer", bus.Message{ContentBytes: 9000, Meta: meta("kind", "fyi")}, quiet},
		{"question", bus.Message{Content: "which branch?", Meta: meta("kind", "question")}, asks},
		{"long question", bus.Message{Content: long, Meta: meta("kind", "question")}, asks},
		{"no kind", bus.Message{Content: "hello"}, asks},
		{"questions marked fyi", bus.Message{Content: bus.ClarifyMarker + " 1. Which?", Meta: meta("kind", "fyi")}, asks},
		{"deadline marked fyi", bus.Message{Content: "merging at 18:00", Meta: meta("kind", "fyi", "proceed_at", "2030-07-10T18:00:00Z")}, asks},
		{"fyi that wants a result", bus.Message{Content: "migrating CI", Meta: meta("kind", "fyi", "wanted", "the failing tests")}, asks},
		{"p0 status", bus.Message{Content: "stop merging", Priority: "p0", Meta: meta("kind", "status", "state", "running")}, asks},
		{"blocked status", bus.Message{Content: "no access", Meta: meta("kind", "status", "state", "blocked")}, asks},
		{"failing status", bus.Message{Content: "main is red", Meta: meta("kind", "status", "state", "failing")}, asks},
		{"fyi that answers", bus.Message{Content: "done", InReplyTo: "msg_0", Meta: meta("kind", "fyi")}, neither},
		{"fyi in a digest", bus.Message{Content: "merged", Priority: "p3", Digest: true, Meta: meta("kind", "fyi")}, neither},
		{"birdie notice", bus.Message{Content: "gone", From: "birdie", Meta: meta("kind", "status")}, neither},
	} {
		tc.m.ID, tc.m.ThreadID = "msg_1", "thr_1"
		if tc.m.From == "" {
			tc.m.From = "peer"
		}
		text := PushText(tc.m)
		got := neither
		if strings.Contains(text, "needs no reply unless") {
			got = quiet
		}
		if strings.Contains(text, "Answer with the birdie") || strings.Contains(text, "Answer them with the birdie") || strings.Contains(text, "and answer with send_message") {
			if got == quiet {
				t.Errorf("%s: asks for an answer and says none is needed", tc.name)
			}
			got = asks
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s:\n%s", tc.name, got, tc.want, text[max(0, len(text)-400):])
		}
		if got != neither && !strings.Contains(text, `in_reply_to "msg_1"`) {
			t.Errorf("%s: doesn't say how to reply", tc.name)
		}
		if strings.Contains(text, informationFooter) != (tc.m.Digest) {
			t.Errorf("%s: triage's wording shown = %v", tc.name, !tc.m.Digest)
		}
	}
	if text := MessageText(bus.Message{ID: "msg_1", From: "peer", Content: "x", Meta: meta("kind", "fyi")}); !strings.Contains(text, "not your user") {
		t.Errorf("an fyi lost the warning that its sender is not the user: %s", text)
	}
}
