package bus_test

import (
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

const (
	firstAnswer   = "raised from p3 to p1 because it is the first answer to a message of that session; "
	firstToAsk    = "raised from p3 to p1 because it is the first answer to a question of that session; "
	askedByKind   = "raised from p3 to p1 because kind=question; "
	askedInText   = "raised from p3 to p1 because it asks a question; "
	replyUnranked = "p3 by the recipient's setting for unranked mail, raised to p1 for a reply to its own message or a question; "
)

func TestOnlyAnAnswerToAMessageThatAskedSomethingIsRaised(t *testing.T) {
	result := bus.SendInput{Kind: "result", Priority: "p3", Content: "Done."}
	p3 := bus.SendInput{Priority: "p3", Kind: "result", Content: "8080"}
	for _, tc := range []struct {
		name         string
		parent, in   bus.SendInput
		setting      map[string]string // of the recipient
		want, reason string
	}{
		{"a question", bus.SendInput{Kind: "question", Priority: "p1", Content: "Which port?"}, p3, nil, "p1", firstToAsk},
		{"a decision", bus.SendInput{Kind: "decision", Priority: "p1", Content: "Ship it?"}, p3, nil, "p1", firstAnswer},
		{"an incident", bus.SendInput{Kind: "incident", Priority: "p1", Content: "The port is taken."}, p3, nil, "p1", firstAnswer},
		{"an ack", bus.SendInput{Kind: "ack", Priority: "p3", Content: "Got it."}, p3, nil, "p1", firstAnswer},
		{"no kind", bus.SendInput{Content: "Which port?"}, p3, nil, "p1", firstAnswer},
		{"an unknown kind", bus.SendInput{Kind: "note", Content: "Which port?"}, p3, nil, "p1", firstAnswer},

		{"a result", result, p3, nil, "p3", ""},
		{"a p1 result", bus.SendInput{Kind: "result", Priority: "p1", Content: "Done."}, p3, nil, "p3", ""},
		{"an fyi", bus.SendInput{Kind: "fyi", Priority: "p3", Content: "The port is open."}, p3, nil, "p3", ""},
		{"a status", bus.SendInput{Kind: "status", State: "running", Priority: "p3", Content: "Tests run."}, p3, nil, "p3", ""},

		{"an fyi with wanted", bus.SendInput{Kind: "fyi", Content: "The port is open.", Meta: map[string]string{"wanted": "the port"}}, p3, nil, "p1", firstAnswer},
		{"a result with wanted", bus.SendInput{Kind: "result", Content: "Done.", Meta: map[string]string{"wanted": "a review"}}, p3, nil, "p1", firstAnswer},
		{"an fyi with proceed_at", bus.SendInput{Kind: "fyi", Content: "I merge then.", ProceedAt: time.Now().Add(time.Hour).Format(time.RFC3339)}, p3, nil, "p1", firstAnswer},
		{"a result with the clarify marker", bus.SendInput{Kind: "result", Content: bus.ClarifyMarker + " 1. Which port?"}, p3, nil, "p1", firstAnswer},
		{"a p0 fyi", bus.SendInput{Kind: "fyi", Priority: "p0", Content: "Stop: the disk is full."}, p3, nil, "p1", firstAnswer},
		{"a blocked status", bus.SendInput{Kind: "status", State: "blocked", Priority: "p1", Content: "I hold until I know the port."}, p3, nil, "p1", firstAnswer},
		{"a failing status", bus.SendInput{Kind: "status", State: "failing", Priority: "p1", Content: "The build fails on your change."}, p3, nil, "p1", firstAnswer},
		{"a result with a decision block", bus.SendInput{Kind: "result", Priority: "p1", Content: "**DECISION:** ship it. Reply: yes | no"}, p3, nil, "p1", firstAnswer},
		{"a result with a decision block in italics", bus.SendInput{Kind: "result", Priority: "p1", Content: "*DECISION:* ship it. Reply: yes | no"}, p3, nil, "p1", firstAnswer},
		{"a result that asks in its text", bus.SendInput{Kind: "result", Priority: "p1", Content: "Done. **Shall I merge it?** The tests are green."}, p3, nil, "p1", firstAnswer},
		{"an fyi that asks at its end", bus.SendInput{Kind: "fyi", Priority: "p3", Content: "The port is open. Is that fine?"}, p3, nil, "p1", firstAnswer},
		{"an fyi that asks with more marks", bus.SendInput{Kind: "fyi", Priority: "p3", Content: "Done. Can you check?! Then I go on."}, p3, nil, "p1", firstAnswer},
		{"an fyi that asks before a no-break space", bus.SendInput{Kind: "fyi", Priority: "p3", Content: "Done. Can you check?\u00a0Then I go on."}, p3, nil, "p1", firstAnswer},
		{"a result with a link", bus.SendInput{Kind: "result", Priority: "p1", Content: "Done: https://example.com/x?page=2&all=1 has it."}, p3, nil, "p3", ""},
		{"a status read from the first line", bus.SendInput{Content: "Status: are the tests green?"}, p3, nil, "p1", firstAnswer},
		{"a result read from the first line", bus.SendInput{Content: "Result - do you have it?"}, p3, nil, "p1", firstAnswer},

		{"a result, answered with questions", result, bus.SendInput{Priority: "p3", Kind: "result", Content: bus.ClarifyMarker + " 1. Which?"}, nil, "p1", askedInText},
		{"a result, answered with questions as kind=question", result, bus.SendInput{Priority: "p3", Kind: "question", Content: bus.ClarifyMarker + " 1. Which?"}, nil, "p1", askedInText},
		{"a question, answered with questions", bus.SendInput{Kind: "question", Content: "Which port?"}, bus.SendInput{Priority: "p3", Kind: "result", Content: bus.ClarifyMarker + " 1. Which host?"}, nil, "p1", firstToAsk},
		{"a result, answered with kind=question", result, bus.SendInput{Priority: "p3", Kind: "question", Content: "Which one?"}, nil, "p1", askedByKind},
		{"a question, answered with kind=question", bus.SendInput{Kind: "question", Content: "Which port?"}, bus.SendInput{Priority: "p3", Kind: "question", Content: "Which host?"}, nil, "p1", firstToAsk},
		{"a result, answered as p1", result, bus.SendInput{Priority: "p1", Kind: "result", Content: "8080"}, nil, "p1", ""},
		{"a result, answered without a priority", result, bus.SendInput{Kind: "result", Content: "8080"}, map[string]string{"unranked_as": "p3"}, "p1", replyUnranked},

		{"off: a question", bus.SendInput{Kind: "question", Content: "Which port?"}, p3, map[string]string{"reply_lift": "off"}, "p3", ""},
		{"all: a result", result, p3, map[string]string{"reply_lift": "all"}, "p1", firstAnswer},
		{"all for its name: a result", result, p3, map[string]string{"reply_lift": "off", "reply_lift:work": "all"}, "p1", firstAnswer},
		{"on for its name: a result", result, p3, map[string]string{"reply_lift": "all", "reply_lift:work": "on"}, "p3", ""},
		{"stored on: a result", result, p3, map[string]string{"reply_lift": "on"}, "p3", ""},
		{"stored on: a question", bus.SendInput{Kind: "question", Content: "Which port?"}, p3, map[string]string{"reply_lift": "on"}, "p1", firstToAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, st := newBus(t)
			b.LoopLimit = -1
			addAgent(t, st, "alice", nil)
			addAgent(t, st, "bob", tc.setting)
			report(t, b, "bob", "desk", "work", bus.TierPush, time.Now())
			tc.parent.To, tc.parent.FromSession = "alice", "desk"
			parent, err := b.Send(t.Context(), "bob", tc.parent)
			if err != nil {
				t.Fatal(err)
			}
			tc.in.InReplyTo = parent.ID
			m, err := b.Send(t.Context(), "alice", tc.in)
			if err != nil || m.Priority != tc.want {
				t.Fatalf("first reply: priority %q, %v; want %q", m.Priority, err, tc.want)
			}
			if !strings.HasPrefix(m.Note, tc.reason) || (tc.reason == "" && strings.Contains(m.Note, "raised")) || strings.Count(m.Note, "raised") > 1 {
				t.Errorf("note = %q, want it to start with %q and to say so once", m.Note, tc.reason)
			}
			if tc.in.Priority != "p3" || tc.in.Kind == "question" {
				return
			}
			later, err := b.Send(t.Context(), "alice", bus.SendInput{InReplyTo: parent.ID, Kind: "result", Priority: "p3", Content: "And 8081."})
			if err != nil || later.Priority != "p3" || strings.Contains(later.Note, "raised") {
				t.Errorf("second reply: priority %q, note %q, %v; want p3 and no reason", later.Priority, later.Note, err)
			}
		})
	}
}

func TestAnAnswerThatGoesToAnotherSessionThanTheAskersKeepsItsP3(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	report(t, b, "bob", "phone", "other", bus.TierPush, time.Now())
	q, err := b.Send(t.Context(), "bob", bus.SendInput{To: "alice", FromSession: "gone", Kind: "question", Content: "Which port?"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "bob/other", InReplyTo: q.ID, Kind: "result", Priority: "p3", Content: "8080"})
	if err != nil || m.ToSession != "phone" || m.Priority != "p3" || strings.Contains(m.Note, "raised") {
		t.Errorf("to %q with %q, note %q, %v; want p3 at phone and no reason", m.ToSession, m.Priority, m.Note, err)
	}
}
