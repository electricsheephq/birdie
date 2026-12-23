package bus_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestAckUnansweredTellsEachSenderOnce(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	first, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Content: "one", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	// Same thread: a notice about one message must not hide the other's.
	second, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Content: "two", Priority: "p3", ThreadID: first.ThreadID})
	if err != nil {
		t.Fatal(err)
	}
	claimed := func(id string) {
		t.Helper()
		if err := st.MarkClaimed(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	claimed(first.ID)
	claimed(second.ID)
	if err := b.AckUnanswered(ctx, "bob", first.ID, "no such reason"); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("an unknown reason gave %v", err)
	}
	for _, id := range []string{first.ID, first.ID, second.ID} { // a repeated call tells nobody again
		if err := b.AckUnanswered(ctx, "bob", id, "cut_off"); err != nil {
			t.Fatal(err)
		}
	}
	told := map[string]string{}
	thread, err := b.Thread(ctx, first.ThreadID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range thread {
		if m.From != bus.SystemSender {
			if m.Status != bus.StatusDelivered {
				t.Errorf("%s is %s", m.ID, m.Status)
			}
			continue
		}
		if _, ok := told[m.InReplyTo]; ok || !strings.Contains(m.Content, m.InReplyTo) {
			t.Errorf("notice %+v", m)
		}
		told[m.InReplyTo] = m.Priority
	}
	if len(told) != 2 || told[first.ID] != "" || told[second.ID] != "p3" {
		t.Errorf("told %v, want an unranked notice for the p1 and a p3 one for the p3", told)
	}
}

func TestAckUnansweredIsSilentOnlyAboutMailThatNeedsNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		in           bus.SendInput
		told         bool
	}{
		{"fyi", "cut_off", bus.SendInput{Kind: "fyi"}, false},
		{"p1 fyi", "cut_off", bus.SendInput{Kind: "fyi", Priority: "p1"}, false},
		{"status", "cut_off", bus.SendInput{Kind: "status", State: "running"}, false},
		{"p0 fyi", "cut_off", bus.SendInput{Kind: "fyi", Priority: "p0"}, true},
		{"blocked status", "cut_off", bus.SendInput{Kind: "status", State: "blocked"}, true},
		{"failing status", "cut_off", bus.SendInput{Kind: "status", State: "failing"}, true},
		{"fyi with a deadline", "cut_off", bus.SendInput{Kind: "fyi", ProceedAt: time.Now().Add(time.Hour).Format(time.RFC3339)}, true},
		{"fyi with questions", "cut_off", bus.SendInput{Kind: "fyi", Content: bus.ClarifyMarker + " 1. Which?"}, true},
		{"fyi that wants a result", "cut_off", bus.SendInput{Kind: "fyi", Meta: map[string]string{"wanted": "the failing tests"}}, true},
		{"guessed status", "cut_off", bus.SendInput{Content: "Status: deploy is broken, can you roll back?"}, true},
		{"p3 result without a known cause", "interrupted", bus.SendInput{Kind: "result"}, false},
		{"p1 without a known cause", "interrupted", bus.SendInput{Kind: "result", Priority: "p1"}, true},
		{"p0 whose turn the user stopped", "stopped", bus.SendInput{Kind: "question", Priority: "p0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, st := newBus(t)
			addAgent(t, st, "alice", nil)
			addAgent(t, st, "bob", nil)
			tc.in.To = "bob"
			if tc.in.Content == "" {
				tc.in.Content = "x"
			}
			if tc.in.Priority == "" {
				tc.in.Priority = "p3"
			}
			m, err := b.Send(ctx, "alice", tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.MarkClaimed(ctx, m.ID); err != nil {
				t.Fatal(err)
			}
			if err := b.AckUnanswered(ctx, "bob", m.ID, tc.reason); err != nil {
				t.Fatal(err)
			}
			thread, err := b.Thread(ctx, m.ThreadID, "alice")
			if err != nil {
				t.Fatal(err)
			}
			if told := len(thread) == 2; told != tc.told || thread[0].Status != bus.StatusDelivered {
				t.Errorf("told = %v, want %v; meta %v, status %s", told, tc.told, m.Meta, thread[0].Status)
			}
		})
	}
}

// A turn can answer and then be cut off. One reply can also answer several messages of a thread.
func TestAckUnansweredIsSilentAfterAReplyOnTheThread(t *testing.T) {
	ctx := t.Context()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	send := func(from, to, thread string) bus.Message {
		t.Helper()
		m, err := b.Send(ctx, from, bus.SendInput{To: to, Content: "x", Priority: "p1", ThreadID: thread})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := send("alice", "bob", "")
	second := send("alice", "bob", first.ThreadID)
	send("bob", "alice", first.ThreadID)
	third := send("alice", "bob", first.ThreadID)
	for _, m := range []bus.Message{first, second, third} {
		if err := st.MarkClaimed(ctx, m.ID); err != nil {
			t.Fatal(err)
		}
		if err := b.AckUnanswered(ctx, "bob", m.ID, "cut_off"); err != nil {
			t.Fatal(err)
		}
	}
	thread, err := b.Thread(ctx, first.ThreadID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	for _, m := range thread {
		if m.From == bus.SystemSender {
			told = append(told, m.InReplyTo)
		}
	}
	if len(told) != 1 || told[0] != third.ID {
		t.Errorf("told about %v, want only %s, which came after the reply", told, third.ID)
	}
}

// A reply to an older message can cross a newer one on the thread, which it doesn't answer.
func TestAReplyToAnOlderMessageDoesNotAnswerANewerOne(t *testing.T) {
	ctx := t.Context()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	send := func(from string, in bus.SendInput) bus.Message {
		t.Helper()
		in.Content = "x"
		m, err := b.Send(ctx, from, in)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	one := send("alice", bus.SendInput{To: "bob"})
	two := send("alice", bus.SendInput{To: "bob", ThreadID: one.ThreadID})
	send("bob", bus.SendInput{InReplyTo: one.ID})
	if err := st.MarkClaimed(ctx, two.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.AckUnanswered(ctx, "bob", two.ID, "cut_off"); err != nil {
		t.Fatal(err)
	}
	thread, err := b.Thread(ctx, one.ThreadID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if last := thread[len(thread)-1]; last.From != bus.SystemSender || last.InReplyTo != two.ID {
		t.Errorf("thread ends with %+v, want a notice about %s", last, two.ID)
	}
}
