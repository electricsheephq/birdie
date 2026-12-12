package bus_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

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
	if r := threadReceipt(t, p.Bus, m); r.State != "held" || !strings.Contains(r.Note, "is no longer open") {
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
