package bus_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestATurnClaimReleasesP3ToAColdSessionAfterAnHour(t *testing.T) {
	p := newPriorityInbox(t)
	p.report(t, p.now.Add(-2*time.Hour))
	m := p.sendToDesk(t, "alice", "p3", "update")
	sent := *p.now
	*p.now = sent.Add(time.Hour - time.Millisecond)
	p.claim(t, "turn")
	*p.now = sent.Add(time.Hour)
	p.claim(t, "turn", m.ID)
}

func TestAColdTurnRecipientsP3NoteSaysWithinAnHour(t *testing.T) {
	p := newPriorityInbox(t)
	p.report(t, p.now.Add(-2*time.Hour))
	p.claim(t, "turn")
	got := p.sendToDesk(t, "alice", "p3", "update").Note
	if want := "otherwise within an hour"; !strings.Contains(got, want) || strings.Contains(got, "12 hours") {
		t.Errorf("note = %q, want it to say %q", got, want)
	}
}

func TestAQuestionTheSenderDeclaredGoesAtLeastAsP1(t *testing.T) {
	for _, tc := range []struct {
		name, kind, priority, content, want string
		raised                              bool
	}{
		{"declared p3", "question", "p3", "Which port?", "p1", true},
		{"declared p1", "question", "p1", "Which port?", "p1", false},
		{"declared p0", "question", "p0", "Which port?", "p0", false},
		{"decision p3 keeps its priority", "decision", "p3", "DECISION: ship?", "p3", false},
		{"result p3 keeps its priority", "result", "p3", "Done.", "p3", false},
		{"inferred from the first line", "", "p3", "Question: which port?", "p3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPriorityInbox(t)
			p.report(t, *p.now)
			m, err := p.Send(context.Background(), "alice", bus.SendInput{To: "bob/desk", Kind: tc.kind, Priority: tc.priority, Content: tc.content, KindAware: true})
			if err != nil || m.Priority != tc.want {
				t.Fatalf("priority %q, %v; want %q", m.Priority, err, tc.want)
			}
			if raised := strings.Contains(m.Note, "raised from p3 to p1 because kind=question"); raised != tc.raised {
				t.Errorf("note %q: raised=%v, want %v", m.Note, raised, tc.raised)
			}
		})
	}
}

func TestAnOverflowP3ToAColdSessionStillGoesWithinTheHour(t *testing.T) {
	p := newPriorityInbox(t)
	p.report(t, p.now.Add(-2*time.Hour))
	first := p.sendToDesk(t, "alice", "p3", strings.Repeat("a", 48<<10))
	second := p.sendToDesk(t, "carol", "p3", strings.Repeat("b", 48<<10))
	*p.now = p.now.Add(time.Hour)
	// Both don't fit one digest; the one left over is an hour old too and the session is still cold.
	p.claim(t, "turn", first.ID)
	*p.now = p.now.Add(bus.Coalesce)
	p.claim(t, "turn", second.ID)
}

func TestTheQuestionFloorHoldsWithKindsOffReplyLiftOffAndADefaultedP3(t *testing.T) {
	for _, tc := range []struct {
		name, priority, kindsMode string
		settings                  map[string]string
		defaulted                 bool
	}{
		{"kinds mode off", "p3", "off", nil, false},
		{"reply lift off", "p3", "", map[string]string{"reply_lift": "off"}, false},
		{"p3 from the unranked setting", "", "", map[string]string{"unranked_as": "p3", "reply_lift": "off"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, st := newBus(t)
			b.LoopLimit = -1
			addAgent(t, st, "alice", nil)
			addAgent(t, st, "bob", tc.settings)
			if tc.kindsMode != "" {
				if err := st.SetState(t.Context(), bus.KindsModeKey, tc.kindsMode); err != nil {
					t.Fatal(err)
				}
			}
			m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "bob", Kind: "question", Priority: tc.priority, Content: "Which port?", KindAware: true})
			if err != nil || m.Priority != "p1" || m.Defaulted != tc.defaulted {
				t.Fatalf("priority %q defaulted %v, %v; want p1 defaulted %v", m.Priority, m.Defaulted, err, tc.defaulted)
			}
		})
	}
}

func TestASenderToAColdTurnRecipientIsWarnedOnlyWhenTheHourMissesItsDeadline(t *testing.T) {
	for _, tc := range []struct {
		deadline time.Duration
		warned   bool
	}{
		{65 * time.Minute, true},
		{75 * time.Minute, false},
	} {
		p := newPriorityInbox(t)
		p.report(t, p.now.Add(-2*time.Hour))
		p.claim(t, "turn")
		m, err := p.Send(context.Background(), "alice", bus.SendInput{To: "bob/desk", Priority: "p3", Content: "update",
			ProceedAt: p.now.Add(tc.deadline).Format(time.RFC3339)})
		if err != nil {
			t.Fatal(err)
		}
		if warned := strings.Contains(m.Note, "after your deadline"); warned != tc.warned {
			t.Errorf("deadline +%v: note %q, warned %v, want %v", tc.deadline, m.Note, warned, tc.warned)
		}
	}
}
