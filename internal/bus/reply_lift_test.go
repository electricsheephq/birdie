package bus_test

import (
	"context"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestReplyLiftUsesTheRecipientsSettingForFirstRepliesAndQuestions(t *testing.T) {
	for _, tc := range []struct{ setting, want string }{
		{"off", "p3"}, {"on", "p1"}, {"", "p1"}, {"invalid", "p1"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			ctx := context.Background()
			b, st := newBus(t)
			addAgent(t, st, "alice", nil)
			addAgent(t, st, "bob", nil)
			for key, value := range map[string]string{"reply_lift": tc.setting, "unranked_as": "p3"} {
				if err := st.SetAgentConfig(ctx, "bob", key, value); err != nil {
					t.Fatal(err)
				}
			}
			report(t, b, "bob", "desk", "work", bus.TierPush, time.Now())
			for _, priority := range []string{"p3", ""} {
				parent, err := b.Send(ctx, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "Which option?"})
				if err != nil {
					t.Fatal(err)
				}
				m, err := b.Send(ctx, "alice", bus.SendInput{InReplyTo: parent.ID, Priority: priority, Content: "Option one"})
				if err != nil || m.Priority != tc.want || m.Defaulted != (priority == "") || m.ToSession != "desk" {
					t.Errorf("reply sent as %q: priority = %q, defaulted = %t, session = %q, err = %v; want %q at desk",
						priority, m.Priority, m.Defaulted, m.ToSession, err, tc.want)
				}
				stored, err := st.GetMessage(ctx, parent.ID)
				if err != nil || stored.Status != bus.StatusReplied {
					t.Errorf("parent status = %q, err = %v; want replied", stored.Status, err)
				}
			}
			for _, test := range []struct{ priority, want string }{
				{"p3", tc.want}, {"", tc.want}, {"p0", "p0"}, {"p1", "p1"},
			} {
				m, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Priority: test.priority, Content: bus.ClarifyMarker + " Which option?"})
				if err != nil || m.Priority != test.want || m.Defaulted != (test.priority == "") {
					t.Errorf("question sent as %q: priority = %q, defaulted = %t, err = %v; want %q",
						test.priority, m.Priority, m.Defaulted, err, test.want)
				}
			}
		})
	}
}

func TestReplyLiftUsesTheNamedOverrideOnlyForMailRoutedToThatSession(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	for key, value := range map[string]string{"reply_lift": "on", "reply_lift:work": "off"} {
		if err := st.SetAgentConfig(ctx, "bob", key, value); err != nil {
			t.Fatal(err)
		}
	}
	report(t, b, "bob", "desk", "work", bus.TierPush, time.Now())
	report(t, b, "bob", "phone", "other", bus.TierPush, time.Now())
	for _, tc := range []struct{ to, want, session string }{
		{"bob/work", "p3", "desk"}, {"bob/desk", "p3", "desk"}, {"bob/work#desk", "p3", "desk"},
		{"bob/other", "p1", "phone"}, {"bob", "p1", ""},
	} {
		m, err := b.Send(ctx, "alice", bus.SendInput{To: tc.to, Priority: "p3", Content: bus.ClarifyMarker + " Which option?"})
		if err != nil || m.Priority != tc.want || m.ToSession != tc.session {
			t.Errorf("send to %s: priority = %q, session = %q, err = %v; want %q at %q",
				tc.to, m.Priority, m.ToSession, err, tc.want, tc.session)
		}
	}
	parent, err := b.Send(ctx, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "Which option?"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := b.Send(ctx, "alice", bus.SendInput{InReplyTo: parent.ID, Priority: "p3", Content: "Option one"})
	if err != nil || m.Priority != "p3" || m.ToSession != "desk" {
		t.Errorf("pinned reply: priority = %q, session = %q, err = %v; want p3 at desk", m.Priority, m.ToSession, err)
	}
}

func TestReplyLiftUsesTheSessionSettingForAnExplicitP3ToAnyDelivery(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", map[string]string{"reply_lift": "on", "reply_lift:work": "off"})
	report(t, b, "bob", "desk", "work", bus.TierPush, time.Now())
	report(t, b, "bob", "phone", "other", bus.TierPush, time.Now())
	for _, tc := range []struct{ to, priority, want, session string }{
		{"bob/work", "p3", "p3", "desk"}, {"bob/work", "p1", "p1", "desk"}, {"bob/work", "p0", "p0", "desk"},
		{"bob/phone", "p3", "p1", "phone"}, // no value for its name: the agent-wide one
	} {
		m, err := b.Send(ctx, "alice", bus.SendInput{To: tc.to, Priority: tc.priority, Content: bus.ClarifyMarker + " Which option?"})
		if err != nil || m.Priority != tc.want || m.ToSession != tc.session || m.Held != "" {
			t.Errorf("send %s to %s: priority = %q, session = %q, held = %q, err = %v; want %q at %s, not held",
				tc.priority, tc.to, m.Priority, m.ToSession, m.Held, err, tc.want, tc.session)
		}
	}
}

func TestReplyLiftOffKeepsALaterUnrankedReplyAtP3(t *testing.T) {
	for _, tc := range []struct{ setting, want string }{{"off", "p3"}, {"", "p1"}} {
		ctx := context.Background()
		b, st := newBus(t)
		addAgent(t, st, "alice", nil)
		addAgent(t, st, "bob", nil)
		for key, value := range map[string]string{"reply_lift": tc.setting, "unranked_as": "p3"} {
			if err := st.SetAgentConfig(ctx, "bob", key, value); err != nil {
				t.Fatal(err)
			}
		}
		report(t, b, "bob", "desk", "work", bus.TierPush, time.Now())
		parent, err := b.Send(ctx, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "request"})
		if err != nil {
			t.Fatal(err)
		}
		for _, content := range []string{"ack", "answer"} {
			m, err := b.Send(ctx, "alice", bus.SendInput{InReplyTo: parent.ID, Content: content})
			if err != nil || m.Priority != tc.want || !m.Defaulted {
				t.Errorf("reply_lift %q, %s: priority = %q, defaulted = %t, err = %v; want %q",
					tc.setting, content, m.Priority, m.Defaulted, err, tc.want)
			}
		}
	}
}
