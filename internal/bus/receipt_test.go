package bus_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestAnAckIsRecordedAndShownToTheSender(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "update")
	p.ack(t, p.claim(t, "", m.ID))
	*p.now = p.now.Add(time.Second)
	if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, "  noted  "); err != nil {
		t.Fatal(err)
	}
	r := threadReceipt(t, p.Bus, m)
	if r.State != "acked" || !r.AckedAt.Equal(*p.now) || r.AckNote != "noted" {
		t.Fatalf("sender's thread receipt = %+v", r)
	}
	sent, err := p.Sent(t.Context(), "alice", "", p.now.Add(-time.Hour), false, 1)
	if err != nil || len(sent) != 1 || sent[0].Receipt == nil || *sent[0].Receipt != r {
		t.Fatalf("sender's sent receipt = %+v, %v", sent, err)
	}
}

func TestAnAckSendsNothingAndWakesNoOne(t *testing.T) {
	p := newPriorityInbox(t)
	ctx := t.Context()
	root := p.send(t, "alice", "p1", "run the check")
	p.ack(t, p.claim(t, "", root.ID))
	question := holdSend(t, p.Bus, "bob", bus.SendInput{
		FromSession: "desk", InReplyTo: root.ID, Content: bus.ClarifyMarker + "\n1. Which check?",
	})
	holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "alice", Thread: root.ThreadID}, question.ID)
	before, err := p.Thread(ctx, root.ThreadID, "bob")
	if err != nil || len(before) != 2 || bus.ThreadStatus(before) != bus.ThreadAwaitingClarification {
		t.Fatalf("before acknowledgement = %+v, %v", before, err)
	}
	senderWake, stopSender := p.WatchWakeups("bob")
	defer stopSender()
	recipientWake, stopRecipient := p.WatchWakeups("alice")
	defer stopRecipient()
	if err := p.Acknowledge(ctx, "alice", "", question.ID, "seen"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-senderWake:
		t.Error("acknowledgement woke the sender")
	case <-recipientWake:
		t.Error("acknowledgement woke the recipient")
	default:
	}
	after, err := p.Thread(ctx, root.ThreadID, "bob")
	if err != nil || len(after) != len(before) {
		t.Fatalf("after acknowledgement = %+v, %v", after, err)
	}
	if after[1].Status != bus.StatusDelivered || bus.ThreadStatus(after) != bus.ThreadAwaitingClarification {
		t.Fatalf("status = %s, thread status = %s", after[1].Status, bus.ThreadStatus(after))
	}
	if n, err := p.Unread(ctx, bus.ReceiveInput{Agent: "bob", Session: "desk"}); err != nil || n != 0 {
		t.Fatalf("sender's unread = %d, %v", n, err)
	}
	if got, err := p.Receive(ctx, "bob", root.ThreadID, 10*time.Millisecond); err != nil || len(got) != 0 {
		t.Fatalf("sender's receive = %+v, %v", got, err)
	}
}

func TestOnlyTheSessionThatTookAMessageCanAckIt(t *testing.T) {
	p := newPriorityInbox(t)
	p.report(t, *p.now)
	report(t, p.Bus, "bob", "sender", "sender", bus.TierPush, *p.now)
	m := holdSend(t, p.Bus, "bob", bus.SendInput{FromSession: "sender", To: "bob/desk", Content: "update"})
	p.ack(t, p.claim(t, "", m.ID))
	for _, session := range []string{"sender", "other", ""} {
		err := p.Acknowledge(t.Context(), "bob", session, m.ID, "")
		if !errors.Is(err, bus.ErrForbidden) || !strings.Contains(err.Error(), "only the session that received this message can acknowledge it") {
			t.Errorf("acknowledgement from session %q = %v, want a session refusal", session, err)
		}
	}
	if r := threadReceipt(t, p.Bus, m); !r.AckedAt.IsZero() {
		t.Fatalf("a refused acknowledgement was recorded: %+v", r)
	}
	if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, ""); err != nil {
		t.Fatal(err)
	}
}

func TestAMessageNotShownYetCannotBeAcked(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "update")
	err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, "")
	if !errors.Is(err, bus.ErrForbidden) || !strings.Contains(err.Error(), "this message hasn't been shown to you yet") {
		t.Fatalf("queued acknowledgement = %v", err)
	}
	p.ack(t, p.claim(t, "", m.ID))
	if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, "seen"); err != nil {
		t.Fatal(err)
	}
	if r := threadReceipt(t, p.Bus, m); r.State != "acked" || !r.AckedAt.Equal(*p.now) || r.AckNote != "seen" {
		t.Fatalf("confirmed receipt = %+v", r)
	}
}

func TestASecondAckChangesNothing(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "update")
	p.ack(t, p.claim(t, "", m.ID))
	start, done := make(chan struct{}), make(chan error, 2)
	for _, note := range []string{"first candidate", "second candidate"} {
		go func() {
			<-start
			done <- p.Acknowledge(t.Context(), "bob", "desk", m.ID, note)
		}()
	}
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	first := threadReceipt(t, p.Bus, m)
	if !first.AckedAt.Equal(*p.now) || (first.AckNote != "first candidate" && first.AckNote != "second candidate") {
		t.Fatalf("receipt after concurrent acknowledgements = %+v", first)
	}
	*p.now = p.now.Add(time.Second)
	if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, "later"); err != nil {
		t.Fatal(err)
	}
	if r := threadReceipt(t, p.Bus, m); r != first {
		t.Fatalf("repeat changed receipt from %+v to %+v", first, r)
	}
}

func TestAnAckNoteIsShortAndNotAQuestion(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "update")
	p.ack(t, p.claim(t, "", m.ID))
	good := strings.Repeat("界", 200)
	for _, tc := range []struct{ note, want string }{
		{good + "界", "an ack note is at most 200 characters; send a message instead"},
		{"  " + bus.ClarifyMarker + "\n1. Which check?", "an ack can't ask a question; send a message"},
	} {
		err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, tc.note)
		if !errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want %q, got %v", tc.want, err)
		}
		if r := threadReceipt(t, p.Bus, m); r.State != bus.StatusDelivered || !r.AckedAt.IsZero() || r.AckNote != "" {
			t.Errorf("refused note changed receipt: %+v", r)
		}
	}
	if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, good); err != nil {
		t.Fatal(err)
	}
	if r := threadReceipt(t, p.Bus, m); r.AckNote != good {
		t.Fatalf("200-character note was not stored: %+v", r)
	}
}

func TestAnAckForAnotherAgentsMessageIsNotFound(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "update")
	p.ack(t, p.claim(t, "", m.ID))
	for _, id := range []string{m.ID, "missing"} {
		if err := p.Acknowledge(t.Context(), "carol", "desk", id, ""); !errors.Is(err, bus.ErrNotFound) {
			t.Errorf("acknowledgement for another agent's message or a missing message = %v, want not found", err)
		}
	}
}

func TestARepliedMessageKeepsItsAckTime(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "update")
	p.ack(t, p.claim(t, "", m.ID))
	ackedAt := *p.now
	if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, "seen"); err != nil {
		t.Fatal(err)
	}
	*p.now = p.now.Add(time.Second)
	holdSend(t, p.Bus, "bob", bus.SendInput{FromSession: "desk", InReplyTo: m.ID, Content: "done"})
	if r := threadReceipt(t, p.Bus, m); r.State != bus.StatusReplied || !r.AckedAt.Equal(ackedAt) || r.AckNote != "seen" {
		t.Fatalf("replied receipt = %+v", r)
	}
}

func threadReceipt(t *testing.T, b *bus.Bus, sent bus.Message) bus.Receipt {
	t.Helper()
	msgs, err := b.ThreadWithReceipts(t.Context(), sent.ThreadID, sent.From)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ID == sent.ID && m.Receipt != nil {
			return *m.Receipt
		}
	}
	t.Fatal("thread did not return the message's receipt")
	return bus.Receipt{}
}

func TestAThreadReadShowsHowFarEachMessageGot(t *testing.T) {
	p := newPriorityInbox(t)
	report(t, p.Bus, "bob", "desk", "work", bus.TierPush, *p.now)
	m := p.sendToDesk(t, "alice", "p1", "answer")
	claim := p.claim(t, "", m.ID)
	showing := threadReceipt(t, p.Bus, m)
	if showing.State != "showing" || showing.Session != "bob · work" || !showing.DeliveredAt.IsZero() || showing.How != "" {
		t.Fatalf("claimed receipt = %+v", showing)
	}
	*p.now = p.now.Add(time.Second)
	p.ack(t, claim)
	delivered := threadReceipt(t, p.Bus, m)
	if delivered.State != bus.StatusDelivered || delivered.Session != "bob · work" || !delivered.DeliveredAt.Equal(*p.now) || delivered.How != "turn" {
		t.Fatalf("confirmed receipt = %+v", delivered)
	}
}

func TestADigestDeliveryIsReportedAsDigest(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p3", "update")
	*p.now = p.now.Add(bus.DigestEvery)
	p.report(t, *p.now)
	p.ack(t, p.claim(t, bus.Turn, m.ID))
	if r := threadReceipt(t, p.Bus, m); r.State != bus.StatusDelivered || r.How != "digest" {
		t.Fatalf("digest receipt = %+v", r)
	}
}

func TestAFoldedStatusIsReportedAsFolded(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	b, _ := holdInbox(t, func() time.Time { return now })
	in := bus.SendInput{To: "bob/work", Content: "update", Priority: "p3", Kind: "status", State: "running"}
	first := holdSend(t, b, "alice", in)
	in.ThreadID = first.ThreadID
	second := holdSend(t, b, "alice", in)
	now = now.Add(bus.DigestEvery)
	report(t, b, "bob", "desk", "work", bus.TierPush, now)
	holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Boundary, Triage: true, Lease: time.Minute}, second.ID)
	if err := b.Ack(t.Context(), "bob", second.ID); err != nil {
		t.Fatal(err)
	}
	if r := threadReceipt(t, b, first); r.State != bus.StatusDelivered || r.How != "folded" {
		t.Fatalf("folded receipt = %+v", r)
	}
	if r := threadReceipt(t, b, second); r.State != bus.StatusDelivered || r.How != "digest" {
		t.Fatalf("lead receipt = %+v", r)
	}
}

func TestAWebhookDeliveryHasNoSession(t *testing.T) {
	d := &fakeDeliverer{kind: "webhook", got: make(chan bus.Message, 1)}
	b, st := newBus(t, d)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "hook", map[string]string{})
	m := holdSend(t, b, "alice", bus.SendInput{To: "hook", Content: "update"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); b.RunDelivery(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitStatus(t, st, m.ID, bus.StatusDelivered)
	if r := threadReceipt(t, b, m); r.State != bus.StatusDelivered || r.How != "webhook" || r.Session != "" || r.DeliveredAt.IsZero() {
		t.Fatalf("webhook receipt = %+v", r)
	}
}

func TestAReceiptFallsBackToTheAddressedSession(t *testing.T) {
	p := newPriorityInbox(t)
	report(t, p.Bus, "bob", "desk", "work", bus.TierPush, *p.now)
	m := p.sendToDesk(t, "alice", "p1", "answer")
	if err := p.EndSession(t.Context(), "bob", "desk"); err != nil {
		t.Fatal(err)
	}
	holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "bob", Thread: m.ThreadID, Lease: time.Minute}, m.ID)
	p.ack(t, []bus.Message{m})
	if r := threadReceipt(t, p.Bus, m); r.State != bus.StatusDelivered || r.Session != "bob · work" || r.How != "" {
		t.Fatalf("sessionless delivery receipt = %+v", r)
	}
}

func TestAQueuedReceiptIsWorkedOutAtReadTime(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "answer")
	if m.Cost == "waits" || m.Cost == "held" {
		t.Fatalf("sent to the open session, got %q (%s)", m.Note, m.Cost)
	}
	if err := p.EndSession(t.Context(), "bob", "desk"); err != nil {
		t.Fatal(err)
	}
	if r := threadReceipt(t, p.Bus, m); r.State != "held" || !strings.Contains(r.Note, "has no birdie right now") {
		t.Fatalf("closed session receipt = %+v", r)
	}
}

func TestAHeldDigestNoteGivesAClockTime(t *testing.T) {
	p := newPriorityInbox(t)
	*p.now = time.Date(2026, 1, 2, 14, 53, 0, 0, time.UTC)
	p.report(t, *p.now)
	p.claim(t, bus.Turn)
	m := p.sendToDesk(t, "alice", "p3", "update")
	want := "held until digest, about " + p.now.Add(bus.DigestEvery).Local().Format("15:04")
	if m.Note != want || m.Cost != "held" {
		t.Fatalf("note = %q (%s), want %q (held)", m.Note, m.Cost, want)
	}
}

func TestAReadLaterShowsTheSameDigestTime(t *testing.T) {
	sentAt := time.Date(2026, 1, 2, 14, 53, 0, 0, time.UTC)
	clock := func(after time.Duration) string { return sentAt.Add(after).Local().Format("15:04") }
	for _, tc := range []struct {
		name, at string
		triage   bool
		digest   time.Duration
		want     string
	}{
		{"turn", bus.Turn, false, 0, "held until digest, about " + clock(bus.DigestEvery)},
		{"triage", bus.Turn, true, 25 * time.Minute, "held until digest, about " + clock(25*time.Minute) + ", or by " + clock(bus.MaxDigest) + " if its owner is mid-conversation"},
		{"midturn", bus.Midturn, false, 0, "held until digest, about " + clock(bus.DigestEvery) + " (by " + clock(bus.Valve) + " in a long turn)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := sentAt
			b, _ := holdInbox(t, func() time.Time { return now })
			holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: tc.at, Triage: tc.triage, Digest: tc.digest})
			m := holdSend(t, b, "alice", bus.SendInput{To: "bob/desk", Content: "update", Priority: "p3"})
			if m.Note != tc.want {
				t.Fatalf("send note = %q, want %q", m.Note, tc.want)
			}
			now = sentAt.Add(15 * time.Minute)
			report(t, b, "bob", "desk", "work", bus.TierPush, sentAt)
			if r := threadReceipt(t, b, m); r.State != "held" || r.Note != tc.want {
				t.Fatalf("later receipt = %+v, want held with note %q", r, tc.want)
			}
		})
	}
}

func TestALapsedClaimReadsAsWaiting(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "answer")
	claim := p.claim(t, "", m.ID)
	leaseUntil := time.UnixMilli(claim[0].LeaseUntil)
	for _, elapsed := range []time.Duration{0, time.Second} {
		*p.now = leaseUntil.Add(elapsed)
		p.report(t, *p.now)
		if r := threadReceipt(t, p.Bus, m); r.State != bus.StatusQueued || r.Note == "" || r.Session != "" || r.How != "" {
			t.Fatalf("receipt at lease deadline + %v = %+v, want queued with a note and no session or how", elapsed, r)
		}
	}
}

func TestAPlainThreadReadCarriesNoReceipts(t *testing.T) {
	p := newPriorityInbox(t)
	m := p.send(t, "alice", "p1", "answer")
	msgs, err := p.Thread(t.Context(), m.ThreadID, m.From)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].ID != m.ID || msgs[0].Receipt != nil {
		t.Fatal("plain thread read must return the message without a receipt")
	}
	threadReceipt(t, p.Bus, m)
}

func TestAThreadReadDescribesOtherReceiptStates(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	addAgent(t, st, "worker", nil)
	if err := st.SetAgentDelivery(t.Context(), "worker", "acp"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, from, to, status, state, how string
		delivered                          bool
	}{
		{"acp", "alice", "worker", bus.StatusQueued, bus.StatusDelivered, "acp", true},
		{"reply before delivery", "alice", "bob", bus.StatusQueued, bus.StatusReplied, "", true},
		{"failed", "alice", "bob", bus.StatusFailed, bus.StatusFailed, "", false},
		{"expired", "alice", "bob", bus.StatusExpired, bus.StatusExpired, "", false},
		{"system", bus.SystemSender, "alice", bus.StatusQueued, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m := bus.Message{ID: tc.name, ThreadID: tc.name, From: tc.from, To: tc.to, Content: "update", Status: tc.status, CreatedAt: time.Now()}
			if err := st.InsertMessage(ctx, m); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "acp":
				if err := st.MarkDelivered(ctx, m.ID, m.CreatedAt); err != nil {
					t.Fatal(err)
				}
			case "reply before delivery":
				holdSend(t, b, "bob", bus.SendInput{InReplyTo: m.ID, Content: "answer"})
			}
			msgs, err := b.ThreadWithReceipts(ctx, m.ThreadID, "alice")
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) == 0 || msgs[0].ID != m.ID {
				t.Fatal("thread did not return the original message first")
			}
			r := msgs[0].Receipt
			if tc.state == "" {
				if r != nil {
					t.Fatalf("system receipt = %+v, want nil", r)
				}
			} else if r == nil || r.State != tc.state || r.How != tc.how || r.Session != "" || r.DeliveredAt.IsZero() == tc.delivered {
				t.Fatalf("receipt = %+v, want state %q, how %q, no session and delivered_at present = %t", r, tc.state, tc.how, tc.delivered)
			}
		})
	}
}

func newDeadlineInbox(t *testing.T) priorityInbox {
	t.Helper()
	p := newPriorityInbox(t)
	*p.now = time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	p.report(t, *p.now)
	return p
}

func TestAnAckWithANoteIsRefusedOnADeadlineMessage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		passed, acked bool
	}{
		{name: "open"},
		{name: "passed", passed: true},
		{name: "already acked", acked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			at := p.now.Add(time.Hour)
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", ProceedAt: at.Format(time.RFC3339)})
			p.ack(t, p.claim(t, "", m.ID))
			if tc.acked {
				if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, ""); err != nil {
					t.Fatal(err)
				}
				*p.now = p.now.Add(time.Minute)
			}
			if tc.passed {
				*p.now = at.Add(time.Minute)
			}
			before := threadReceipt(t, p.Bus, m)
			if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, "HOLD, CI is red"); !errors.Is(err, bus.ErrInvalid) {
				t.Errorf("ack with a note = %v, want invalid request", err)
			}
			after := threadReceipt(t, p.Bus, m)
			if after != before {
				t.Errorf("refused ack changed receipt from %+v to %+v", before, after)
			}
			if !tc.passed && !tc.acked {
				want := "open until " + at.Local().Format("15:04")
				if after.Deadline != want || !after.AckedAt.IsZero() || after.AckNote != "" {
					t.Errorf("receipt = %+v, want deadline %q and no ack", after, want)
				}
			}
		})
	}
}

func TestAnAckRecordsANoteOnlyWithoutADeadline(t *testing.T) {
	for _, tc := range []struct {
		name, note, wantNote string
		deadline             bool
	}{
		{name: "no note", deadline: true},
		{name: "blank note", note: " \t\n", deadline: true},
		{name: "no deadline", note: "HOLD, CI is red", wantNote: "HOLD, CI is red"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			in := bus.SendInput{To: "bob/desk", Content: "update"}
			wantDeadline := ""
			if tc.deadline {
				in.ProceedAt = p.now.Add(time.Hour).Format(time.RFC3339)
				wantDeadline = "acked at " + p.now.Local().Format("15:04")
			}
			m := holdSend(t, p.Bus, "alice", in)
			p.ack(t, p.claim(t, "", m.ID))
			if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, tc.note); err != nil {
				t.Fatal(err)
			}
			if r := threadReceipt(t, p.Bus, m); r.Deadline != wantDeadline || !r.AckedAt.Equal(*p.now) || r.AckNote != tc.wantNote {
				t.Fatalf("receipt = %+v, want deadline %q and ack note %q", r, wantDeadline, tc.wantNote)
			}
		})
	}
}

func TestAnAckWithANoteDoesNotRevealAnotherAgentsDeadlineMessage(t *testing.T) {
	p := newDeadlineInbox(t)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", ProceedAt: p.now.Add(time.Hour).Format(time.RFC3339)})
	p.ack(t, p.claim(t, "", m.ID))
	if err := p.Acknowledge(t.Context(), "carol", "desk", m.ID, "HOLD, CI is red"); !errors.Is(err, bus.ErrNotFound) {
		t.Fatalf("ack for another agent's message = %v, want not found", err)
	}
}

func TestProceedAtIsStoredByTheBusOnly(t *testing.T) {
	p := newDeadlineInbox(t)
	now := *p.now
	local := now.Add(17 * time.Hour)
	offset := now.Add(time.Hour).In(time.FixedZone("input", 3*60*60))
	for _, tc := range []struct {
		input string
		want  time.Time
	}{
		{local.Local().Format("15:04"), local},
		{offset.Format(time.RFC3339), offset},
		{now.Add(bus.MaxProceed).Format(time.RFC3339), now.Add(bus.MaxProceed)},
		{"", time.Time{}},
	} {
		in := bus.SendInput{To: "bob/desk", Content: "update", ProceedAt: tc.input,
			Meta: map[string]string{"proceed_at": now.Add(-time.Hour).Format(time.RFC3339)}}
		m := holdSend(t, p.Bus, "alice", in)
		thread, err := p.Thread(t.Context(), m.ThreadID, m.From)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if !tc.want.IsZero() {
			want = tc.want.UTC().Format(time.RFC3339)
		}
		if got := thread[0].Meta["proceed_at"]; got != want || m.Meta["proceed_at"] != want {
			t.Errorf("proceed_at %q stored as %q and returned as %q, want %q", tc.input, got, m.Meta["proceed_at"], want)
		}
	}
	for _, input := range []string{
		now.Add(-time.Minute).Format(time.RFC3339),
		now.Add(bus.MaxProceed + time.Second).Format(time.RFC3339),
		"garbage",
	} {
		_, err := p.Send(t.Context(), "alice", bus.SendInput{To: "bob/desk", Content: "update", ProceedAt: input})
		if !errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "proceed_at must be a local HH:MM or an RFC3339 time, in the future and at most 7 days away") {
			t.Errorf("proceed_at %q: got %v, want invalid deadline", input, err)
		}
	}
}

func TestADeadlineMessageMustFitInADigest(t *testing.T) {
	p := newDeadlineInbox(t)
	in := bus.SendInput{To: "bob/desk", Priority: "p3", ProceedAt: p.now.Add(time.Hour).Format(time.RFC3339),
		Content: strings.Repeat("x", bus.MaxDigestBytes)}
	holdSend(t, p.Bus, "alice", in)
	in.Content += "x"
	_, err := p.Send(t.Context(), "alice", in)
	if !errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "a message with proceed_at must be under 64 KB") {
		t.Fatalf("oversized deadline message: got %v, want invalid content size", err)
	}
}

func TestADeadlineNeverChangesDelivery(t *testing.T) {
	p := newDeadlineInbox(t)
	p.claim(t, bus.Turn)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", Priority: "p3",
		ProceedAt: p.now.Add(2 * time.Hour).Format(time.RFC3339)})
	if m.Priority != "p3" || m.Cost != "held" {
		t.Fatalf("send result: priority %q, cost %q, want held p3", m.Priority, m.Cost)
	}
	p.claim(t, bus.Turn)
	*p.now = p.now.Add(bus.DigestEvery)
	p.report(t, *p.now)
	p.claim(t, bus.Turn, m.ID)
}

func TestTheSendNoteWarnsWhenADigestLandsAfterTheDeadline(t *testing.T) {
	const short = "your deadline is under 10 minutes away, so silence can't count: move the deadline"
	const late = "it must arrive 10 minutes before"
	for _, tc := range []struct {
		name string
		left time.Duration
		warn string
	}{
		{"digest inside the notice window", bus.DigestEvery + 5*time.Minute, late},
		{"digest at the notice boundary", bus.DigestEvery + bus.MinNotice, ""},
		{"deadline two hours out", 2 * time.Hour, ""},
		{"under ten minutes", 5 * time.Minute, short},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			p.claim(t, bus.Turn)
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", Priority: "p3",
				ProceedAt: p.now.Add(tc.left).Format(time.RFC3339)})
			due := p.now.Add(bus.DigestEvery).Local().Format("15:04")
			if !strings.HasPrefix(m.Note, "held until digest, about "+due) {
				t.Fatalf("send note = %q, want digest due at %s", m.Note, due)
			}
			if strings.Contains(m.Note, short) != (tc.warn == short) || strings.Contains(m.Note, late) != (tc.warn == late) {
				t.Fatalf("send note = %q, want warning %q", m.Note, tc.warn)
			}
			if tc.warn == late && !strings.Contains(m.Note, "held until about "+due+", after your deadline") {
				t.Fatalf("send note = %q, want warning with estimated delivery time", m.Note)
			}
			if tc.warn == late && !strings.Contains(m.Note, "send p1 or move the deadline") {
				t.Fatalf("send note = %q, want digest advice", m.Note)
			}
		})
	}
}

func TestTheDeadlineWarningUsesTheInboxHoldEnd(t *testing.T) {
	p := newDeadlineInbox(t)
	until := p.now.Add(50 * time.Minute)
	setHold(t, p.Bus, until)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Priority: "p3", Content: "update",
		ProceedAt: p.now.Add(40 * time.Minute).Format(time.RFC3339)})
	want := "; held until about " + until.Local().Format("15:04") + ", after your deadline (it must arrive 10 minutes before): move the deadline"
	if !strings.Contains(m.Note, want) || strings.Contains(m.Note, "send p1") {
		t.Fatalf("send note = %q, want %q", m.Note, want)
	}
}

func TestTheDeadlineWarningUsesTheMidConversationDigestBound(t *testing.T) {
	now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	b, _ := holdInbox(t, func() time.Time { return now })
	holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Turn, Triage: true})
	m := holdSend(t, b, "alice", bus.SendInput{To: "bob/desk", Priority: "p3", Content: "update",
		ProceedAt: now.Add(40 * time.Minute).Format(time.RFC3339)})
	// Red check: use the usual digest estimate as due during triage.
	if want := "; held until about " + now.Add(bus.MaxDigest).Local().Format("15:04") + ", after your deadline"; !strings.Contains(m.Note, want) {
		t.Fatalf("send note = %q, want %q", m.Note, want)
	}
}

func TestADeadlineUnderAnHourWarnsWhenHeldWithNoKnownDeliveryTime(t *testing.T) {
	const warning = "; it may arrive after your deadline: move it or send p1"
	p := newDeadlineInbox(t)
	p.claim(t, bus.Midturn)
	for _, left := range []time.Duration{5 * time.Minute, 59 * time.Minute, time.Hour} {
		m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Priority: "p1", Content: "update",
			ProceedAt: p.now.Add(left).Format(time.RFC3339)})
		if m.Cost != "held" || strings.Contains(m.Note, warning) != (left < time.Hour) {
			t.Fatalf("send with %v left: cost = %q, note = %q", left, m.Cost, m.Note)
		}
	}
}

func TestWaitingForASessionWarnsEvenWhenTheDeadlineIsTwoHoursAway(t *testing.T) {
	const warning = "; it waits for the recipient to open a session, which may be after your deadline: move the deadline"
	p := newDeadlineInbox(t)
	for _, left := range []time.Duration{5 * time.Minute, 2 * time.Hour} {
		m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "carol", Priority: "p1", Content: "update",
			ProceedAt: p.now.Add(left).Format(time.RFC3339)})
		if m.Cost != "waits" || !strings.Contains(m.Note, warning) || strings.Contains(m.Note, "send p1") {
			t.Fatalf("send with %v left: cost = %q, note = %q, want %q", left, m.Cost, m.Note, warning)
		}
	}
}

func TestTheDeadlineResultIsWorkedOutOnRead(t *testing.T) {
	clock := func(t time.Time) string { return t.Local().Format("15:04") }
	for _, tc := range []struct {
		name                    string
		notice, replyAt, readAt time.Duration
		ack, deadlineShown      bool
		unanswered              bool
		silent                  bool // the sender gets no notice about it
		stopped                 bool // by the recipient's user
		want                    func(time.Time) string
	}{
		{name: "open", readAt: -30 * time.Minute, want: func(at time.Time) string { return "open until " + clock(at) }},
		{name: "queued at the deadline", want: func(time.Time) string { return "passed, not delivered in time" }},
		{name: "delivered five minutes early", notice: 5 * time.Minute, want: func(time.Time) string { return "passed, not delivered in time" }},
		{name: "delivered fifteen minutes early", notice: 15 * time.Minute, readAt: time.Minute, deadlineShown: true, want: func(at time.Time) string {
			return "passed, delivered " + clock(at.Add(-15*time.Minute)) + ", no reply"
		}},
		{name: "delivered fifteen minutes early without showing the deadline", notice: 15 * time.Minute, readAt: time.Minute,
			want: func(time.Time) string { return "passed, nothing shows the recipient saw the deadline: not consent" }},
		{name: "delivered fifteen minutes early to a turn that never answered", notice: 15 * time.Minute, readAt: time.Minute, deadlineShown: true, unanswered: true,
			want: func(time.Time) string { return "passed, the turn that showed it ended without an answer: not consent" }},
		{name: "delivered fifteen minutes early to a turn that never answered, with no notice", notice: 15 * time.Minute, readAt: time.Minute, deadlineShown: true, unanswered: true, silent: true,
			want: func(time.Time) string { return "passed, nothing shows the recipient saw the deadline: not consent" }},
		{name: "delivered fifteen minutes early to a turn the user stopped", notice: 15 * time.Minute, readAt: time.Minute, deadlineShown: true, unanswered: true, stopped: true,
			want: func(time.Time) string { return "passed, nothing shows the recipient saw the deadline: not consent" }},
		// Red check: use Before instead of !After at the notice boundary.
		{name: "delivered exactly ten minutes early", notice: bus.MinNotice, deadlineShown: true, want: func(at time.Time) string {
			return "passed, delivered " + clock(at.Add(-bus.MinNotice)) + ", no reply"
		}},
		{name: "delivered one second inside the notice window", notice: bus.MinNotice - time.Second, want: func(time.Time) string {
			return "passed, not delivered in time"
		}},
		{name: "reply before the deadline", notice: 15 * time.Minute, replyAt: -5 * time.Minute, readAt: -time.Minute, want: func(at time.Time) string {
			return "replied at " + clock(at.Add(-5*time.Minute))
		}},
		{name: "reply after the deadline and after an ack", notice: 15 * time.Minute, replyAt: 5 * time.Minute, readAt: 10 * time.Minute,
			ack: true, want: func(at time.Time) string { return "replied at " + clock(at.Add(5*time.Minute)) }},
		{name: "ack before the deadline", notice: 15 * time.Minute, ack: true, readAt: -time.Minute, want: func(at time.Time) string {
			return "acked at " + clock(at.Add(-14*time.Minute))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			at := p.now.Add(time.Hour)
			priority, reason := "p1", "blocked"
			if tc.silent {
				priority, reason = "p3", "interrupted"
			}
			if tc.stopped {
				reason = "stopped"
			}
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", Priority: priority,
				ProceedAt: at.Format(time.RFC3339)})
			if tc.notice > 0 {
				*p.now = at.Add(-tc.notice)
				p.report(t, *p.now)
				claimed := claimDeadlineMessage(t, p, m, tc.deadlineShown)
				if tc.unanswered {
					if err := p.AckUnanswered(t.Context(), "bob", m.ID, reason, claimed.LeaseUntil); err != nil {
						t.Fatal(err)
					}
				} else {
					p.ack(t, []bus.Message{claimed})
				}
			}
			if tc.ack {
				*p.now = p.now.Add(time.Minute)
				if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, ""); err != nil {
					t.Fatal(err)
				}
			}
			if tc.replyAt != 0 {
				*p.now = at.Add(tc.replyAt)
				holdSend(t, p.Bus, "bob", bus.SendInput{To: "alice", FromSession: "desk", ThreadID: m.ThreadID, Content: "HOLD"})
			}
			*p.now = at.Add(tc.readAt)
			if got, want := threadReceipt(t, p.Bus, m).Deadline, tc.want(at); got != want {
				t.Fatalf("deadline = %q, want %q", got, want)
			}
		})
	}
}

func claimDeadlineMessage(t *testing.T, p priorityInbox, m bus.Message, shown bool) bus.Message {
	t.Helper()
	msgs, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk", Thread: m.ThreadID,
		Lease: 2 * time.Minute, DeadlineShown: shown})
	if err != nil || len(msgs) != 1 || msgs[0].ID != m.ID || msgs[0].LeaseUntil == 0 {
		t.Fatalf("claim = %+v, %v, want a lease for %s", msgs, err, m.ID)
	}
	return msgs[0]
}

func TestAReclaimedMessageUsesTheNewTakersDeadlineCapability(t *testing.T) {
	for _, tc := range []struct {
		name                string
		first, next, expire bool
	}{
		{name: "returned then taken without showing the deadline", first: true},
		{name: "returned then taken with the deadline shown", next: true},
		{name: "expired then taken without showing the deadline", first: true, expire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			at := p.now.Add(time.Hour)
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", Priority: "p1",
				ProceedAt: at.Format(time.RFC3339)})
			first := claimDeadlineMessage(t, p, m, tc.first)
			wantIDs := []string{m.ID}
			if !tc.expire {
				if tc.first {
					// The legacy claim takes a returned row and an expired row in the same batch.
					other := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", ThreadID: m.ThreadID,
						Content: "another update", Priority: "p1", ProceedAt: at.Format(time.RFC3339)})
					claimDeadlineMessage(t, p, other, true)
					wantIDs = append(wantIDs, other.ID)
				}
				if err := p.Nack(t.Context(), "bob", m.ID, first.LeaseUntil); err != nil {
					t.Fatal(err)
				}
				rows, err := p.Thread(t.Context(), m.ThreadID, "alice")
				if err != nil || len(rows) == 0 || rows[0].ID != m.ID || rows[0].Status != bus.StatusQueued ||
					rows[0].Trace == nil || rows[0].Trace.DeadlineShown {
					t.Fatalf("returned claim retained deadline evidence: %+v, %v", rows, err)
				}
			}
			*p.now = at.Add(-15 * time.Minute)
			p.report(t, *p.now)
			holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "bob", Session: "desk", Thread: m.ThreadID, DeadlineShown: tc.next}, wantIDs...)
			want := "passed, nothing shows the recipient saw the deadline: not consent"
			if tc.next {
				want = "passed, delivered " + p.now.Local().Format("15:04") + ", no reply"
			}
			*p.now = at.Add(time.Minute)
			for _, id := range wantIDs {
				m.ID = id
				if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
					t.Errorf("%s deadline = %q, want %q", id, got, want)
				}
			}
		})
	}
}

func TestAMessageOnAnotherThreadOverridesOpenAckedAndPassed(t *testing.T) {
	for _, state := range []string{"open", "acked", "passed"} {
		t.Run(state, func(t *testing.T) {
			p := newDeadlineInbox(t)
			at := p.now.Add(time.Hour)
			holdSend(t, p.Bus, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "same timestamp"})
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", ProceedAt: at.Format(time.RFC3339)})
			*p.now = at.Add(-20 * time.Minute)
			p.report(t, *p.now)
			p.ack(t, p.claim(t, "", m.ID))
			if state == "acked" {
				if err := p.Acknowledge(t.Context(), "bob", "desk", m.ID, ""); err != nil {
					t.Fatal(err)
				}
			}
			*p.now = at.Add(-5 * time.Minute)
			reply := holdSend(t, p.Bus, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "HOLD"})
			if reply.ThreadID == m.ThreadID {
				t.Fatal("expected a new thread")
			}
			if state == "passed" {
				*p.now = at
			}
			// The message sent before the deadline message at the same timestamp can't count.
			want := "message from recipient at " + reply.CreatedAt.Local().Format("15:04") + " in " + reply.ThreadID + ": read it"
			if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
				t.Fatalf("thread deadline = %q, want %q", got, want)
			}
			sent, err := p.Sent(t.Context(), "alice", "", m.CreatedAt, false, 1)
			if err != nil || len(sent) != 1 || sent[0].Receipt == nil || sent[0].Receipt.Deadline != want {
				t.Fatalf("sent rows = %+v, %v, want deadline %q", sent, err, want)
			}
		})
	}
}

func TestALaterMessageCountsEvenWhenItsTimestampIsNotLater(t *testing.T) {
	for _, tc := range []struct {
		name string
		step time.Duration
	}{
		{"same millisecond", 0},
		{"clock moved back", -time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update",
				ProceedAt: p.now.Add(time.Hour).Format(time.RFC3339)})
			*p.now = p.now.Add(tc.step)
			reply := holdSend(t, p.Bus, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "HOLD"})
			if reply.ThreadID == m.ThreadID {
				t.Fatal("expected a new thread")
			}
			want := "message from recipient at " + reply.CreatedAt.Local().Format("15:04") + " in " + reply.ThreadID + ": read it"
			if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
				t.Fatalf("deadline = %q, want %q", got, want)
			}
		})
	}
}

func TestSameAgentMailToTheSenderCounts(t *testing.T) {
	for _, tc := range []struct {
		name, fromSession string
		sameThread        bool
	}{
		{"own session on a new thread", "sender", false},
		{"recipient on a new thread", "desk", false},
		{"sibling session on a new thread", "other", false},
		{"sibling session on the same thread", "other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeadlineInbox(t)
			report(t, p.Bus, "bob", "sender", "sender", bus.TierPush, *p.now)
			report(t, p.Bus, "bob", "other", "other", bus.TierPush, *p.now)
			at := p.now.Add(time.Hour)
			m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", Content: "update",
				ProceedAt: at.Format(time.RFC3339)})
			*p.now = p.now.Add(time.Minute)
			in := bus.SendInput{To: "bob/desk", FromSession: tc.fromSession, Content: "HOLD"}
			if tc.fromSession != "sender" {
				in.To = "bob/sender"
			}
			if tc.sameThread {
				in.ThreadID = m.ThreadID
			}
			reply := holdSend(t, p.Bus, "bob", in)
			clock := reply.CreatedAt.Local().Format("15:04")
			want := "open until " + at.Local().Format("15:04")
			if tc.sameThread {
				want = "replied at " + clock
			} else if tc.fromSession != "sender" {
				want = "message from recipient at " + clock + " in " + reply.ThreadID + ": read it"
			}
			if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
				t.Fatalf("deadline = %q, want %q", got, want)
			}
		})
	}
}

// A name alone doesn't tell sessions of one agent apart, so the store compares the sessions too.
func TestMailBetweenOtherSessionsOfTheAgentIsNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, sender, addressed, takenBy string // the notice
		from, to, content                string // the later message
		counts                           bool
	}{
		{"two other sessions", "sender", "desk", "", "third", "fourth", "keep hold of it", false},
		{"the recipient to the sender", "sender", "desk", "", "desk", "sender", "wait", true},
		{"another session to the sender", "sender", "desk", "", "third", "sender", "wait", true},
		{"the recipient to no session", "sender", "desk", "third", "desk", "", "wait", true},
		{"the recipient to another session", "sender", "desk", "", "desk", "third", "wait", false},
		{"the recipient's HOLD to another session", "sender", "desk", "", "desk", "third", "\n **Hold** it", true},
		{"a HOLD between two others, as after /clear", "sender", "desk", "", "third", "fourth", "Re your notice: HOLD", true},
		{"a HOLD far down between two others", "sender", "desk", "", "third", "fourth", strings.Repeat("x", 200) + " HOLD", false},
		{"a longer word that starts with hold between two others", "sender", "desk", "", "third", "fourth", "Holding until the build is green", false},
		{"hold alone between two others", "sender", "desk", "", "third", "fourth", "hold", true},
		{"HOLD as part of a word between two others", "sender", "desk", "", "third", "fourth", "raise THRESHOLD to 5", false},
		{"HOLD behind a quote mark between two others", "sender", "desk", "", "third", "fourth", "> - _hold_ this", true},
		{"another session to the recipient", "sender", "desk", "", "third", "desk", "wait", false},
		{"no session to the recipient", "sender", "desk", "third", "", "desk", "wait", true},
		{"no session to another session", "sender", "desk", "third", "", "fourth", "wait", false},
		{"the recipient to itself", "sender", "desk", "third", "desk", "desk", "wait", true},
		{"the taker to itself", "sender", "desk", "third", "third", "third", "wait", true},
		{"the sender to no session", "sender", "", "", "sender", "", "wait", false},
		{"sender unknown, two other sessions", "", "desk", "", "third", "fourth", "wait", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notice := bus.Message{From: "bob", FromSession: tc.sender, To: "bob", ToSession: tc.addressed, Trace: &bus.Trace{TakenBy: tc.takenBy}}
			if got := countsAsAnswer(t, notice, tc.from, tc.to, tc.content); got != tc.counts {
				t.Fatalf("counts = %v, want %v", got, tc.counts)
			}
		})
	}
	t.Run("another agent, from any session to any", func(t *testing.T) {
		notice := bus.Message{From: "bob", FromSession: "sender", To: "alice", ToSession: "desk", Trace: &bus.Trace{TakenBy: "desk"}}
		if !countsAsAnswer(t, notice, "phone", "third", "wait") {
			t.Fatal("another agent's objection was missed")
		}
	})
}

// countsAsAnswer reports whether a later message from notice's recipient to its sender counts as the answer.
func countsAsAnswer(t *testing.T, notice bus.Message, from, to, content string) bool {
	t.Helper()
	now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	_, st := holdInbox(t, func() time.Time { return now })
	notice.ID, notice.ThreadID, notice.Content, notice.Status, notice.CreatedAt = "msg_notice", "thr_notice", "update", bus.StatusQueued, now
	later := bus.Message{ID: "msg_later", ThreadID: "thr_later", From: notice.To, FromSession: from, To: notice.From, ToSession: to,
		Content: content, Status: bus.StatusQueued, CreatedAt: now}
	for _, m := range []bus.Message{notice, later} {
		if err := st.InsertMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	at, _, err := st.FirstMessageFromRecipient(t.Context(), notice)
	if err != nil {
		t.Fatal(err)
	}
	return !at.IsZero()
}

func TestAnObjectionThatMissesTheSendersSessionCounts(t *testing.T) {
	p := newDeadlineInbox(t)
	report(t, p.Bus, "bob", "sender", "sender", bus.TierPush, *p.now)
	report(t, p.Bus, "bob", "other", "other", bus.TierPush, *p.now)
	at := p.now.Add(time.Hour)
	first := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", Content: "hello"})
	holdSend(t, p.Bus, "bob", bus.SendInput{InReplyTo: first.ID, FromSession: "desk", Content: "hello back"})
	m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", Content: "update", ProceedAt: at.Format(time.RFC3339)})
	deadline := func(want string) {
		t.Helper()
		sent, err := p.Sent(t.Context(), "bob", "sender", m.CreatedAt, false, 1)
		if err != nil || len(sent) != 1 || sent[0].ID != m.ID || sent[0].Receipt.Deadline != want {
			t.Fatalf("sent = %+v, %v, want deadline %q", sent, err, want)
		}
		if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
			t.Fatalf("deadline = %q, want %q", got, want)
		}
	}
	holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/other", FromSession: "desk", Content: "something else"})
	deadline("open until " + at.Local().Format("15:04"))
	// The recipient's session gets its real id; what it wrote and got moves along.
	if err := p.ReportSession(t.Context(), "bob", "desk2", bus.SessionInput{Name: "desk", Tier: bus.TierPush, ActiveAt: *p.now, Replaces: "desk"}); err != nil {
		t.Fatal(err)
	}
	holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk#desk2", ThreadID: first.ThreadID, FromSession: "desk2", Content: "please wait"})
	deadline("message from recipient at " + p.now.Local().Format("15:04") + " in " + first.ThreadID + ": read it")
}

// The sender's session read it, though it was meant for a session that closed.
func TestAnObjectionTheSendersSessionTookFromAClosedOneCounts(t *testing.T) {
	p := newDeadlineInbox(t)
	report(t, p.Bus, "bob", "sender", "sender", bus.TierPush, *p.now)
	report(t, p.Bus, "bob", "third", "third", bus.TierPush, *p.now)
	at := p.now.Add(time.Hour)
	m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", Content: "update", ProceedAt: at.Format(time.RFC3339)})
	later := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/third", FromSession: "desk", Content: "Stop the merge"})
	if got, want := threadReceipt(t, p.Bus, m).Deadline, "open until "+at.Local().Format("15:04"); got != want {
		t.Fatalf("before the sender has it: deadline = %q, want %q", got, want)
	}
	if err := p.EndSession(t.Context(), "bob", "third"); err != nil {
		t.Fatal(err)
	}
	holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "bob", Session: "sender", Thread: later.ThreadID, Lease: time.Minute}, later.ID)
	want := "message from recipient at " + later.CreatedAt.Local().Format("15:04") + " in " + later.ThreadID + ": read it"
	if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
		t.Fatalf("deadline = %q, want %q", got, want)
	}
}

// An objection without HOLD can land beside the session that sent the notice.
func TestAnObjectionBesideTheSendersSessionCounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		send   func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput
		counts bool
	}{
		{"another session with the sender's name", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			in.To = "bob/api"
			return in
		}, true},
		{"the default session, when only the agent is named", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			for k, v := range map[string]string{"fallback": "off", "default_session": "main"} {
				if err := st.SetAgentConfig(t.Context(), "bob", k, v); err != nil {
					t.Fatal(err)
				}
			}
			report(t, p.Bus, "bob", "main-id", "main", bus.TierPush, *p.now)
			in.To = "bob"
			return in
		}, true},
		{"a third session, in a thread with the sender", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			first := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/sender", FromSession: "desk", Content: "hi"})
			in.To, in.ThreadID = "bob/third", first.ThreadID
			return in
		}, true},
		{"a third session, in a thread without the sender", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			first := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/third", FromSession: "desk", Content: "hi"})
			in.To, in.ThreadID = "bob/third", first.ThreadID
			return in
		}, false},
		{"somebody else's own notice that mentions HOLD", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			in.FromSession, in.To, in.Content = "third", "bob/desk", "I merge B at 18:00 unless you reply HOLD"
			in.ProceedAt = p.now.Add(2 * time.Hour).Format(time.RFC3339)
			return in
		}, false},
		{"the recipient's own notice with HOLD in it", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			in.To, in.Content = "bob/third", "Re your merge: HOLD. Mine goes at 18:00"
			in.ProceedAt = p.now.Add(2 * time.Hour).Format(time.RFC3339)
			return in
		}, true},
		{"a third session, in a thread the sender only took a message of", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			report(t, p.Bus, "bob", "gone", "gone", bus.TierPush, *p.now)
			first := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/gone", FromSession: "desk", Content: "hi"})
			if err := p.EndSession(t.Context(), "bob", "gone"); err != nil {
				t.Fatal(err)
			}
			holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "bob", Session: "sender", Thread: first.ThreadID, Lease: time.Minute}, first.ID)
			in.To, in.ThreadID = "bob/third", first.ThreadID
			return in
		}, true},
		{"somebody else's notice that starts with HOLD", func(p priorityInbox, st *store.SQLite, in bus.SendInput) bus.SendInput {
			in.FromSession, in.To, in.Content = "third", "bob/desk", "HOLD the merge. I look at it at 18:00"
			in.ProceedAt = p.now.Add(2 * time.Hour).Format(time.RFC3339)
			return in
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
			b, st := holdInbox(t, func() time.Time { return now })
			p := priorityInbox{b, &now}
			report(t, p.Bus, "bob", "desk", "desk", bus.TierPush, now)
			report(t, p.Bus, "bob", "sender", "api", bus.TierPush, *p.now)
			report(t, p.Bus, "bob", "third", "third", bus.TierPush, *p.now)
			in := tc.send(p, st, bus.SendInput{FromSession: "desk", Content: "Please wait, the build is red"})
			at := p.now.Add(time.Hour)
			m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", Content: "update", ProceedAt: at.Format(time.RFC3339)})
			if in.To == "bob/api" { // a second one, used more recently
				now = now.Add(time.Minute)
				report(t, p.Bus, "bob", "twin", "api", bus.TierPush, now)
			}
			later := holdSend(t, p.Bus, "bob", in)
			if later.ToSession == "sender" || later.ToSession == "" {
				t.Fatalf("the test needs mail that misses the sender, got %q", later.ToSession)
			}
			got := threadReceipt(t, p.Bus, m).Deadline
			if strings.HasPrefix(got, "message from recipient") != tc.counts {
				t.Fatalf("to %q: deadline = %q, want counted = %v", later.ToSession, got, tc.counts)
			}
		})
	}
}

func TestANoticeThatOnlyTheSenderHasIsNeverConsent(t *testing.T) {
	const want = "went to the sender's own session: not consent"
	t.Run("addressed to itself", func(t *testing.T) {
		p := newDeadlineInbox(t)
		m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "desk", Content: "update", ProceedAt: p.now.Add(time.Hour).Format(time.RFC3339)})
		if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
			t.Fatalf("deadline = %q, want %q", got, want)
		}
	})
	t.Run("taken back from a closed session", func(t *testing.T) {
		p := newDeadlineInbox(t)
		at := p.now.Add(time.Hour)
		report(t, p.Bus, "bob", "other", "other", bus.TierPush, *p.now)
		m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/other", FromSession: "desk", Content: "update", ProceedAt: at.Format(time.RFC3339)})
		if err := p.EndSession(t.Context(), "bob", "other"); err != nil {
			t.Fatal(err)
		}
		take := func() { // with birdie's note that the other session closed
			t.Helper()
			got, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk", Thread: m.ThreadID, DeadlineShown: true, Lease: time.Minute})
			if err != nil || len(got) == 0 || got[0].ID != m.ID {
				t.Fatalf("took %+v, %v, want the notice first", got, err)
			}
		}
		take()
		if err := p.Nack(t.Context(), "bob", m.ID); err != nil {
			t.Fatal(err)
		}
		if got := threadReceipt(t, p.Bus, m).Deadline; got != "open until "+at.Local().Format("15:04") {
			t.Fatalf("given back: deadline = %q", got)
		}
		take()
		if err := p.Ack(t.Context(), "bob", m.ID); err != nil {
			t.Fatal(err)
		}
		*p.now = at.Add(time.Minute)
		if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
			t.Fatalf("deadline = %q, want %q", got, want)
		}
	})
}

func TestSessionlessSameAgentMailCountsAsAReply(t *testing.T) {
	for _, path := range []string{"same thread", "new thread"} {
		t.Run(path, func(t *testing.T) {
			p := newDeadlineInbox(t)
			m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", Content: "update",
				ProceedAt: p.now.Add(time.Hour).Format(time.RFC3339)})
			*p.now = p.now.Add(time.Minute)
			in := bus.SendInput{To: "bob/desk", Content: "HOLD"}
			if path == "same thread" {
				in.ThreadID = m.ThreadID
			}
			reply := holdSend(t, p.Bus, "bob", in)
			if m.FromSession != "" || reply.FromSession != "" || (reply.ThreadID == m.ThreadID) != (path == "same thread") {
				t.Fatal("expected a sessionless send and reply on the requested thread")
			}
			clock := reply.CreatedAt.Local().Format("15:04")
			want := "message from recipient at " + clock + " in " + reply.ThreadID + ": read it"
			if path == "same thread" {
				want = "replied at " + clock
			}
			if got := threadReceipt(t, p.Bus, m).Deadline; got != want {
				t.Fatalf("deadline = %q, want %q", got, want)
			}
		})
	}
}

func TestAnUnknownRecipientCannotSupplyDeadlineConsent(t *testing.T) {
	now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	b, st := holdInbox(t, func() time.Time { return now })
	at := now.Add(time.Hour)
	m := holdSend(t, b, "alice", bus.SendInput{To: "bob", Content: "update", ProceedAt: at.Format(time.RFC3339)})
	if err := st.MarkDelivered(t.Context(), m.ID, at.Add(-bus.MinNotice)); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAgent(t.Context(), "bob"); err != nil {
		t.Fatal(err)
	}
	now = at
	if got, want := threadReceipt(t, b, m).Deadline, "passed, recipient unknown: not consent"; got != want {
		t.Fatalf("deadline = %q, want %q", got, want)
	}
}

func TestAWebhookDeliveryCannotSupplyDeadlineConsent(t *testing.T) {
	now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	b, st := holdInbox(t, func() time.Time { return now })
	if err := st.SetAgentDelivery(t.Context(), "bob", "webhook"); err != nil {
		t.Fatal(err)
	}
	at := now.Add(time.Hour)
	m := holdSend(t, b, "alice", bus.SendInput{To: "bob", Content: "update", ProceedAt: at.Format(time.RFC3339)})
	if err := st.MarkDelivered(t.Context(), m.ID, at.Add(-bus.MinNotice)); err != nil {
		t.Fatal(err)
	}
	now = at
	// Red check: omit the webhook result.
	if got, want := threadReceipt(t, b, m).Deadline, "passed, delivered to a webhook: not consent"; got != want {
		t.Fatalf("deadline = %q, want %q", got, want)
	}
}

func TestAnACPDeliveryWithoutAReplyIsNotConsent(t *testing.T) {
	now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	b, st := holdInbox(t, func() time.Time { return now })
	if err := st.SetAgentDelivery(t.Context(), "bob", "acp"); err != nil {
		t.Fatal(err)
	}
	at := now.Add(time.Hour)
	m := holdSend(t, b, "alice", bus.SendInput{To: "bob", Content: "update", ProceedAt: at.Format(time.RFC3339)})
	if err := st.MarkDelivered(t.Context(), m.ID, at.Add(-bus.MinNotice)); err != nil {
		t.Fatal(err)
	}
	now = at
	// Without an answer, the agent may never have been prompted (its reply limit).
	if got, want := threadReceipt(t, b, m).Deadline, "passed, nothing shows the recipient saw the deadline: not consent"; got != want {
		t.Fatalf("deadline = %q, want %q", got, want)
	}
}

func TestTheSendersOwnFollowUpIsNotAReply(t *testing.T) {
	p := newDeadlineInbox(t)
	report(t, p.Bus, "bob", "sender", "sender", bus.TierPush, *p.now)
	at := p.now.Add(time.Hour)
	m := holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", Content: "update",
		ProceedAt: at.Format(time.RFC3339)})
	*p.now = p.now.Add(time.Minute)
	holdSend(t, p.Bus, "bob", bus.SendInput{To: "bob/desk", FromSession: "sender", ThreadID: m.ThreadID, Content: "more detail"})
	if got, want := threadReceipt(t, p.Bus, m).Deadline, "open until "+at.Local().Format("15:04"); got != want {
		t.Fatalf("deadline = %q, want %q", got, want)
	}
}

func TestAnotherSessionOfTheRecipientCountsAsAReply(t *testing.T) {
	p := newDeadlineInbox(t)
	report(t, p.Bus, "bob", "other", "other", bus.TierPush, *p.now)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update",
		ProceedAt: p.now.Add(time.Hour).Format(time.RFC3339)})
	*p.now = p.now.Add(time.Minute)
	reply := holdSend(t, p.Bus, "bob", bus.SendInput{FromSession: "other", InReplyTo: m.ID, Content: "HOLD"})
	if got, want := threadReceipt(t, p.Bus, m).Deadline, "replied at "+reply.CreatedAt.Local().Format("15:04"); got != want {
		t.Fatalf("deadline = %q, want %q", got, want)
	}
}

func TestNothingHappensAtTheDeadline(t *testing.T) {
	p := newDeadlineInbox(t)
	at := p.now.Add(time.Hour)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update",
		ProceedAt: at.Format(time.RFC3339)})
	wake, stop := p.WatchWakeups("alice")
	defer stop()
	*p.now = at.Add(time.Minute)
	if got := threadReceipt(t, p.Bus, m).Deadline; got != "passed, not delivered in time" {
		t.Fatalf("deadline = %q", got)
	}
	thread, err := p.Thread(t.Context(), m.ThreadID, "alice")
	if err != nil || len(thread) != 1 || thread[0].Status != bus.StatusQueued || thread[0].Receipt != nil {
		t.Fatalf("plain thread read = %+v, %v, want the original queued message without receipts", thread, err)
	}
	inbox, err := p.Receive(t.Context(), "alice", "", 0)
	if err != nil || len(inbox) != 0 {
		t.Fatalf("sender's inbox = %+v, %v, want empty", inbox, err)
	}
	select {
	case <-wake:
		t.Fatal("deadline woke the sender")
	default:
	}
}

func TestListSentShowsTheSameDeadlineResult(t *testing.T) {
	p := newDeadlineInbox(t)
	at := p.now.Add(time.Hour)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/desk", Content: "update", ProceedAt: at.Format(time.RFC3339)})
	*p.now = p.now.Add(time.Minute)
	reply := holdSend(t, p.Bus, "bob", bus.SendInput{FromSession: "desk", InReplyTo: m.ID, Content: "HOLD"})
	want := threadReceipt(t, p.Bus, m)
	if want.Deadline != "replied at "+reply.CreatedAt.Local().Format("15:04") {
		t.Fatalf("thread deadline = %q, want the recipient's reply", want.Deadline)
	}
	sent, err := p.Sent(t.Context(), "alice", "", p.now.Add(-time.Hour), false, 1)
	if err != nil || len(sent) != 1 || sent[0].Receipt == nil || *sent[0].Receipt != want ||
		sent[0].Meta["proceed_at"] != at.UTC().Format(time.RFC3339) {
		t.Fatalf("sent rows = %+v, %v, want deadline and receipt %+v", sent, err, want)
	}
}
