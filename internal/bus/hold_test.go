package bus_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func holdInbox(t *testing.T, clock func() time.Time) (*bus.Bus, *store.SQLite) {
	t.Helper()
	b, st := newBus(t)
	b.Now = clock
	for _, name := range []string{"alice", "bob", "me"} {
		addAgent(t, st, name, nil)
	}
	if err := st.SetAgentConfig(t.Context(), "bob", "triage", "on"); err != nil {
		t.Fatal(err)
	}
	report(t, b, "bob", "desk", "work", bus.TierPush, clock())
	return b, st
}

func setHold(t *testing.T, b *bus.Bus, until time.Time) bus.Session {
	t.Helper()
	s, err := b.SetHold(t.Context(), "bob", "desk", until)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func holdSend(t *testing.T, b *bus.Bus, from string, in bus.SendInput) bus.Message {
	t.Helper()
	m, err := b.Send(t.Context(), from, in)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func holdClaim(t *testing.T, b *bus.Bus, in bus.ReceiveInput, want ...string) {
	t.Helper()
	msgs, err := b.ReceiveFor(t.Context(), in)
	var got []string
	for _, m := range msgs {
		got = append(got, m.ID)
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("claim %+v got %v, %v; want %v", in, got, err, want)
	}
}

func TestHoldFiltersEveryPushPositionAndAllowsExplicitReads(t *testing.T) {
	for _, at := range []string{bus.Midturn, bus.Boundary, bus.Turn, ""} {
		name := at
		if name == "" {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			b, st := holdInbox(t, func() time.Time { return now })
			asked := holdSend(t, b, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "question"})
			until := now.Add(time.Hour)
			setHold(t, b, until)
			reply := holdSend(t, b, "alice", bus.SendInput{To: "bob", InReplyTo: asked.ID, Priority: "p1", Content: "answer"})
			p3 := holdSend(t, b, "alice", bus.SendInput{To: "bob/work", ThreadID: asked.ThreadID, Priority: "p3", Content: "update"})
			unranked := holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Content: "unranked"})
			p0 := holdSend(t, b, "alice", bus.SendInput{To: "bob/work", ThreadID: asked.ThreadID, Priority: "p0", Content: "urgent"})
			owner := holdSend(t, b, "me", bus.SendInput{To: "bob/work", Content: "owner"})
			for i, sender := range []string{bus.SystemSender, bus.LegacySystemSender} {
				m := bus.Message{ID: []string{"sys-1", "sys-2"}[i], ThreadID: "notice", From: sender, To: "bob", ToSession: "desk", Status: bus.StatusQueued, CreatedAt: now, Content: "notice"}
				if err := st.InsertMessage(t.Context(), m); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.HasPrefix(reply.Note, "held: bob · work holds its inbox until "+until.Local().Format("15:04")) || reply.Cost != "held" ||
				strings.Contains(p0.Note, "holds its inbox") {
				t.Fatalf("notes: reply %q (%s), p0 %q", reply.Note, reply.Cost, p0.Note)
			}
			agents, err := b.Agents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if i := slices.IndexFunc(agents, func(a bus.Agent) bool { return a.Name == "bob" }); i < 0 ||
				!strings.Contains(agents[i].Sessions[0].DeliveryNote, "hold until "+until.Local().Format("15:04")) {
				t.Fatalf("agents = %+v", agents)
			}
			now = now.Add(bus.CoalesceMax)
			in := bus.ReceiveInput{Agent: "bob", Session: "desk"}
			if n, err := b.Unread(t.Context(), in); err != nil || n != 4 {
				t.Fatalf("unread = %d, %v", n, err)
			}
			push := in
			push.Push, push.At, push.Triage = true, at, true
			holdClaim(t, b, push, p0.ID, owner.ID, "sys-1", "sys-2")
			holdClaim(t, b, push)
			thread := in
			thread.Thread = asked.ThreadID
			holdClaim(t, b, thread, reply.ID, p3.ID)
			holdClaim(t, b, in, unranked.ID)
		})
	}
}

func TestHoldSurvivesReportsAndRestartBeforeAOneShotDigest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length time.Duration
		cold   bool
	}{
		{"recent digest", 10 * time.Second, false},
		{"cold turn", 10 * time.Second, true},
		{"busy owner at sixty minutes", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			b, st := holdInbox(t, func() time.Time { return now })
			in := bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Turn, Triage: true}
			send := func(priority string) bus.Message {
				return holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Priority: priority, Content: priority})
			}
			previous := send("p3")
			urgent := send("p0")
			now = now.Add(bus.CoalesceMax)
			holdClaim(t, b, in, urgent.ID, previous.ID)
			now = now.Add(5 * time.Minute)
			if tc.cold {
				now = now.Add(time.Hour)
			}
			until := now.Add(tc.length)
			setHold(t, b, until)
			if err := b.EndSession(t.Context(), "bob", "desk"); err != nil {
				t.Fatal(err)
			}
			active := now.Add(-5 * time.Minute)
			if tc.cold {
				active = active.Add(-time.Hour)
			}
			report(t, b, "bob", "desk", "work", bus.TierPush, active)
			b = bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
			b.Now = func() time.Time { return now }
			update := send("p3")
			holdClaim(t, b, in)
			now = until
			in.OwnerBusy = !tc.cold
			if in.OwnerBusy {
				in.OwnerAt = now
			}
			report(t, b, "bob", "desk", "work", bus.TierPush, active)
			holdClaim(t, b, in, update.ID)
			later := send("p3")
			holdClaim(t, b, in)
			now = now.Add(bus.CoalesceMax)
			holdClaim(t, b, in)
			holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk"}, later.ID)
		})
	}
}

func TestHoldWakesWaitingPushOnExpiryOrClear(t *testing.T) {
	for _, clear := range []bool{false, true} {
		b, _ := holdInbox(t, time.Now)
		d := 180 * time.Millisecond
		if clear {
			d = time.Hour
		}
		setHold(t, b, time.Now().Add(d))
		var want []string
		for _, priority := range []string{"p3", "", "p1"} {
			want = append(want, holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Content: "queued", Priority: priority}).ID)
		}
		type answer struct {
			ids []string
			err error
		}
		done := make(chan answer, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		go func() {
			msgs, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, Wait: 3 * time.Second})
			var ids []string
			for _, m := range msgs {
				ids = append(ids, m.ID)
			}
			done <- answer{ids, err}
		}()
		select {
		case got := <-done:
			t.Fatalf("clear=%v: returned during hold: %+v", clear, got)
		case <-time.After(35 * time.Millisecond):
		}
		if clear {
			setHold(t, b, time.Time{})
		}
		select {
		case got := <-done:
			if got.err != nil || !slices.Equal(got.ids, want) {
				t.Fatalf("clear=%v: got %+v; want %v", clear, got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("clear=%v: push did not wake", clear)
		}
		cancel()
	}
}

func TestHoldRefusesEndsInThePastOrPastTwelveHours(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	b, _ := holdInbox(t, func() time.Time { return now })
	want := now.Add(12 * time.Hour)
	if got := setHold(t, b, want).HoldUntil; !got.Equal(want) {
		t.Fatalf("hold until %v; want %v", got, want)
	}
	for _, end := range []time.Time{now.Add(-time.Minute), now, want.Add(time.Minute)} {
		_, err := b.SetHold(t.Context(), "bob", "desk", end)
		if !errors.Is(err, bus.ErrInvalid) || end.After(now) && !strings.Contains(err.Error(), "12 hours") {
			t.Fatalf("end %v: %v", end, err)
		}
	}
}

func TestHoldReleaseGivesReadyMailSpaceBeforeTheDigest(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			b, st := holdInbox(t, func() time.Time { return now })
			if err := st.SetAgentConfig(t.Context(), "bob", "triage", mode); err != nil {
				t.Fatal(err)
			}
			until := now.Add(time.Minute)
			setHold(t, b, until)
			var digest []string
			for i := range 3 {
				in := bus.SendInput{
					To: "bob/work", Priority: "p3", Content: strings.Repeat(string(rune('a'+i)), 30<<10),
				}
				if i == 2 {
					in.Kind, in.State = "status", "blocked"
				}
				m := holdSend(t, b, "alice", in)
				digest = append(digest, m.ID)
			}
			p1 := holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Priority: "p1", Content: "answer"})
			unranked := holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Content: "unranked"})
			in := bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Midturn, Triage: mode == "on"}
			holdClaim(t, b, in)
			now = until
			if in.Triage {
				digest = []string{digest[2], digest[0], digest[1]}
			}
			holdClaim(t, b, in, p1.ID, unranked.ID, digest[0], digest[1])
			holdClaim(t, b, in)
			holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk"}, digest[2])
		})
	}
}

func TestHoldClearWithoutAHoldLeavesAFreshDigestWaiting(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	b, _ := holdInbox(t, func() time.Time { return now })
	in := bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Boundary}
	p3 := holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Priority: "p3", Content: "fresh update"})
	holdClaim(t, b, in)
	if end := setHold(t, b, time.Time{}).HoldUntil; !end.IsZero() {
		t.Errorf("clearing a session that never held set hold_until to %v", end)
	}
	holdClaim(t, b, in)
	holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk"}, p3.ID)
}

func TestHoldMovesFromAStandInAndKeepsTheLaterEnd(t *testing.T) {
	for _, existing := range []time.Duration{0, time.Hour / 2, 2 * time.Hour} {
		t.Run(existing.String(), func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			b, _ := holdInbox(t, func() time.Time { return now })
			report(t, b, "bob", "proc-1", "", bus.TierPush, now)
			if _, err := b.SetHold(t.Context(), "bob", "proc-1", now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if existing > 0 {
				report(t, b, "bob", "real-1", "", bus.TierPush, now)
				if _, err := b.SetHold(t.Context(), "bob", "real-1", now.Add(existing)); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.ReportSession(t.Context(), "bob", "real-1", bus.SessionInput{Tier: bus.TierPush, Replaces: "proc-1"}); err != nil {
				t.Fatal(err)
			}
			s, err := b.Session(t.Context(), "bob", "real-1")
			want := now.Add(max(time.Hour, existing))
			if err != nil || !s.HoldUntil.Equal(want) {
				t.Fatalf("replacement hold = %v, %v; want %v", s.HoldUntil, err, want)
			}
		})
	}
}

func TestHoldClearedAfterAMoveStaysClearedWhenTheStandInMovesAgain(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	b, _ := holdInbox(t, func() time.Time { return now })
	ctx := t.Context()
	report(t, b, "bob", "proc-1", "", bus.TierPush, now)
	if _, err := b.SetHold(ctx, "bob", "proc-1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := b.ReportSession(ctx, "bob", "real-1", bus.SessionInput{Tier: bus.TierPush, Replaces: "proc-1"}); err != nil {
		t.Fatal(err)
	}
	if s, err := b.Session(ctx, "bob", "proc-1"); err != nil || !s.HoldUntil.IsZero() {
		t.Fatalf("stand-in after the move: hold = %v, err = %v; want none", s.HoldUntil, err)
	}
	if _, err := b.SetHold(ctx, "bob", "real-1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bob", Session: "real-1", Push: true, At: bus.Boundary}); err != nil {
		t.Fatal(err) // spends the release
	}
	// The bridge falls back to its stand-in for a moment, then names the real session again.
	report(t, b, "bob", "proc-1", "", bus.TierPush, now)
	if err := b.ReportSession(ctx, "bob", "real-1", bus.SessionInput{Tier: bus.TierPush, Replaces: "proc-1"}); err != nil {
		t.Fatal(err)
	}
	if s, err := b.Session(ctx, "bob", "real-1"); err != nil || !s.HoldUntil.IsZero() {
		t.Fatalf("real session after a second move: hold = %v, err = %v; want none", s.HoldUntil, err)
	}
}

func TestHoldSendNoteAppliesOnlyToPushSessions(t *testing.T) {
	for _, mode := range []string{"pull", "pull-only", "turn"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			b, _ := holdInbox(t, func() time.Time { return now })
			switch mode {
			case "pull-only":
				if _, err := b.SetPullOnly(t.Context(), "bob/work", true); err != nil {
					t.Fatal(err)
				}
			default:
				report(t, b, "bob", "desk", "work", mode, now)
			}
			in := bus.SendInput{To: "bob/work", Priority: "p1", Content: "answer"}
			before := holdSend(t, b, "alice", in)
			setHold(t, b, now.Add(time.Hour))
			during := holdSend(t, b, "alice", in)
			if during.Note != before.Note || during.Cost != before.Cost {
				t.Fatalf("send during hold = %q (%s); want %q (%s)", during.Note, during.Cost, before.Note, before.Cost)
			}
		})
	}
}

func TestHoldSendNoteDoesNotCountHeldMailAsReady(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	b, _ := holdInbox(t, func() time.Time { return now })
	setHold(t, b, now.Add(time.Hour))
	holdSend(t, b, "alice", bus.SendInput{To: "bob/work", Priority: "p1", Content: "held answer"})
	holdClaim(t, b, bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Boundary})
	p3 := holdSend(t, b, "me", bus.SendInput{To: "bob/work", Priority: "p3", Content: "owner update"})
	if want := "held until digest, about " + now.Add(bus.DigestEvery).Local().Format("15:04") + " (by " + now.Add(bus.Valve).Local().Format("15:04") + " in a long turn)"; p3.Note != want || p3.Cost != "held" {
		t.Fatalf("owner update got %q (%s); want %q (held)", p3.Note, p3.Cost, want)
	}
}
