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

func TestASenderSeesThatAQuestionWasShownAndNotAnswered(t *testing.T) {
	deadline := time.Now().Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name  string
		in    bus.SendInput
		after string // what bob does before the turn ends, or who sent it
		told  bool
	}{
		{"question", bus.SendInput{Kind: "question", Priority: "p1"}, "", true},
		{"decision", bus.SendInput{Kind: "decision", Priority: "p0"}, "", true},
		{"deadline", bus.SendInput{Kind: "fyi", ProceedAt: deadline}, "", true},
		{"numbered questions", bus.SendInput{Kind: "result", Content: bus.ClarifyMarker + " 1. Which?"}, "", true},
		{"an owner's decision is an answer", bus.SendInput{Kind: "decision"}, "sent by the owner", false},
		{"fyi", bus.SendInput{Kind: "fyi"}, "", false},
		{"urgent fyi", bus.SendInput{Kind: "fyi", Priority: "p0"}, "", false},
		{"blocked status", bus.SendInput{Kind: "status", State: "blocked"}, "", false},
		{"result", bus.SendInput{Kind: "result", Priority: "p1"}, "", false},
		{"no kind", bus.SendInput{Priority: "p1"}, "", false},
		{"question answered", bus.SendInput{Kind: "question"}, "reply", false},
		{"question answered on its thread", bus.SendInput{Kind: "question"}, "thread", false},
		{"question, and mail to someone else", bus.SendInput{Kind: "question"}, "other", true},
	} {
		for _, reason := range []string{"silent", "cannot_reply"} {
			t.Run(tc.name+"/"+reason, func(t *testing.T) {
				ctx := t.Context()
				b, st := newBus(t)
				for _, name := range []string{"alice", "bob", "eva"} {
					addAgent(t, st, name, nil)
				}
				in, from := tc.in, "alice"
				if tc.after == "sent by the owner" {
					from = "eva"
				}
				in.To = "bob"
				if in.Content == "" {
					in.Content = "x"
				}
				if in.Priority == "" {
					in.Priority = "p3"
				}
				m, err := b.Send(ctx, from, in)
				if err != nil {
					t.Fatal(err)
				}
				if err := st.MarkClaimed(ctx, m.ID); err != nil {
					t.Fatal(err)
				}
				switch tc.after {
				case "reply":
					_, err = b.Send(ctx, "bob", bus.SendInput{To: from, Content: "yes", InReplyTo: m.ID})
				case "thread":
					_, err = b.Send(ctx, "bob", bus.SendInput{To: from, Content: "yes", ThreadID: m.ThreadID})
				case "other":
					_, err = b.Send(ctx, "bob", bus.SendInput{To: "eva", Content: "hello"})
				}
				if err != nil {
					t.Fatal(err)
				}
				for range 2 { // a repeated call tells nobody again
					if err := b.AckUnanswered(ctx, "bob", m.ID, reason); err != nil {
						t.Fatal(err)
					}
				}
				thread, err := b.Thread(ctx, m.ThreadID, from)
				if err != nil {
					t.Fatal(err)
				}
				var notices []bus.Message
				for _, x := range thread {
					if x.From == bus.SystemSender {
						notices = append(notices, x)
					}
				}
				if !tc.told {
					if len(notices) != 0 {
						t.Fatalf("told %+v", notices)
					}
					return
				}
				if len(notices) != 1 || !strings.HasPrefix(notices[0].Content, "Shown, not answered: ") ||
					notices[0].InReplyTo != m.ID || notices[0].Priority != "p3" {
					t.Fatalf("notices = %+v, want one p3 notice", notices)
				}
			})
		}
	}
}

// Silence is consent only from a recipient that could have objected.
func TestSilenceIsConsentOnlyWhenTheRecipientCouldReply(t *testing.T) {
	for reason, want := range map[string]string{
		"silent":       ", no reply",
		"cannot_reply": "not consent",
	} {
		t.Run(reason, func(t *testing.T) {
			p := newDeadlineInbox(t)
			at := p.now.Add(time.Hour)
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "I merge then", Priority: "p1",
				ProceedAt: at.Format(time.RFC3339)})
			*p.now = at.Add(-15 * time.Minute)
			p.report(t, *p.now)
			claimed := claimDeadlineMessage(t, p, m, true)
			if err := p.AckUnanswered(t.Context(), "bob", m.ID, reason, claimed.LeaseUntil); err != nil {
				t.Fatal(err)
			}
			*p.now = at.Add(time.Minute)
			if got := threadReceipt(t, p.Bus, m).Deadline; !strings.HasSuffix(got, want) {
				t.Errorf("deadline = %q, want it to end with %q", got, want)
			}
		})
	}
}

// Settling a digest settles the statuses folded into it: each is judged by itself.
func TestAFoldedMessageIsJudgedByItself(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	b, _ := holdInbox(t, func() time.Time { return now })
	in := bus.SendInput{To: "bob/work", Content: "update", Priority: "p3", Kind: "status", State: "running"}
	first := holdSend(t, b, "alice", in)
	in.ThreadID = first.ThreadID
	second := holdSend(t, b, "alice", in)
	now = now.Add(bus.DigestEvery)
	report(t, b, "bob", "desk", "work", bus.TierPush, now)
	holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Boundary, Triage: true, Lease: time.Minute}, second.ID)
	if err := b.AckUnanswered(t.Context(), "bob", second.ID, "cannot_reply"); err != nil {
		t.Fatal(err)
	}
	thread, err := b.Thread(t.Context(), first.ThreadID, "alice")
	if err != nil || len(thread) != 2 || thread[0].Status != bus.StatusDelivered || thread[1].Status != bus.StatusDelivered {
		t.Fatalf("thread = %+v, %v, want both delivered and no notice", thread, err)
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
