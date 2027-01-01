package bus_test

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

type bundled struct {
	priorityInbox
	st *store.SQLite
}

// newBundled is bob's chat "desk", tagged with entries, at a full minute.
func newBundled(t *testing.T, entries ...string) bundled {
	t.Helper()
	b, st := newBus(t)
	for _, name := range []string{"alice", "bob", "carol", "me"} {
		addAgent(t, st, name, nil)
	}
	now := time.Now().Truncate(time.Minute)
	b.Now = func() time.Time { return now }
	b.LoopLimit = -1
	p := bundled{priorityInbox{b, &now}, st}
	p.report(t, now)
	p.tag(t, entries...)
	return p
}

func (p bundled) tag(t *testing.T, entries ...string) {
	t.Helper()
	value, err := p.BundleSetting(t.Context(), entries)
	if err == nil {
		err = p.st.SetState(t.Context(), bus.BundleKey, value)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// pass lets time go by while bob's chat works, so its cache stays warm.
func (p bundled) pass(t *testing.T, d time.Duration) {
	t.Helper()
	*p.now = p.now.Add(d)
	p.report(t, *p.now)
}

var atRest = []string{bus.Boundary, bus.Turn}

func TestATaggedChatGetsAllItsLettersOnceTheOldestIsOldEnough(t *testing.T) {
	for _, at := range atRest {
		t.Run(at, func(t *testing.T) {
			p := newBundled(t, "bob#desk=10m")
			update := p.sendToDesk(t, "alice", "p3", "update")
			p.pass(t, 2*time.Minute) // a p3 doesn't start the clock
			first := p.sendToDesk(t, "alice", "p1", "first")
			p.pass(t, 4*time.Minute)
			unranked := p.sendToDesk(t, "carol", "", "unranked")
			p.pass(t, 3*time.Minute)
			last := p.sendToDesk(t, "carol", "p1", "last")
			p.pass(t, 3*time.Minute-time.Millisecond)
			p.claim(t, at)
			p.pass(t, time.Millisecond)
			p.ack(t, p.claim(t, at, first.ID, unranked.ID, last.ID, update.ID))

			// An unranked letter starts the clock as well, and the next bundle counts from its own oldest.
			next := p.sendToDesk(t, "carol", "", "next")
			p.pass(t, 10*time.Minute-time.Millisecond)
			p.claim(t, at)
			p.pass(t, time.Millisecond)
			p.claim(t, at, next.ID)
		})
	}
}

func TestABundleOfMoreThanFiftyLettersGoesWhole(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		var want []string
		for range 60 {
			want = append(want, p.sendToDesk(t, "alice", "p1", "answer").ID)
		}
		p.pass(t, 10*time.Minute)
		p.claim(t, at, want...)
	}
}

func TestAP0TakesTheWaitingBundleAlong(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		answer := p.sendToDesk(t, "alice", "p1", "answer")
		update := p.sendToDesk(t, "alice", "p3", "update")
		p.pass(t, time.Minute)
		p.claim(t, at)
		stop := p.sendToDesk(t, "carol", "p0", "stop")
		p.pass(t, bus.Coalesce)
		p.claim(t, at, stop.ID, answer.ID, update.ID)
	}
}

func TestTheOwnersLettersAndBirdiesNoticesPassABundleAlone(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		answer := p.sendToDesk(t, "alice", "p1", "answer")
		update := p.sendToDesk(t, "alice", "p3", "update")
		p.pass(t, time.Minute)
		var alone []string
		for i, from := range []string{"me", bus.SystemSender, bus.LegacySystemSender} {
			id := fmt.Sprintf("msg_%d", i)
			if err := p.st.InsertMessage(t.Context(), bus.Message{ID: id, ThreadID: "thr_" + id, From: from, To: "bob", ToSession: "desk",
				Content: "now", Priority: []string{"", "p1", "p1"}[i], Status: bus.StatusQueued, CreatedAt: *p.now}); err != nil {
				t.Fatal(err)
			}
			alone = append(alone, id)
		}
		p.pass(t, bus.Coalesce)
		p.ack(t, p.claim(t, at, alone...))
		p.claim(t, at)
		p.pass(t, 9*time.Minute)
		p.claim(t, at, answer.ID, update.ID)
	}
}

func TestALetterWithADeadlineBeforeItsBundleDoesNotWait(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		*p.now = time.Now().Truncate(time.Minute).Add(time.Hour) // Send checks a deadline by the real clock, too
		p.report(t, *p.now)
		start := *p.now
		write := func(deadline time.Duration) string {
			m, err := p.Send(t.Context(), "alice", bus.SendInput{To: "bob/desk", Content: "I go on then", Priority: "p1",
				ProceedAt: start.Add(deadline).Format(time.RFC3339)})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(m.Note, "deadline") {
				t.Errorf("a deadline in %v: %s", deadline, m.Note)
			}
			return m.ID
		}
		near := write(21*time.Minute - time.Second) // on its own it would go at 10, too late for silence to count
		p.pass(t, 10*time.Second)
		p.ack(t, p.claim(t, at, near))

		p.pass(t, 50*time.Second)
		first := p.sendToDesk(t, "alice", "p1", "first") // at 1, so the bundle goes at 11
		p.pass(t, 4*time.Minute)
		late := write(22 * time.Minute)
		near = write(22*time.Minute - time.Second)
		p.pass(t, 10*time.Second)
		p.ack(t, p.claim(t, at, near))
		p.pass(t, 6*time.Minute)
		p.claim(t, at, first.ID, late)
	}
}

func TestAP3ThatCannotWaitDoesNotWaitForABundle(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=30m")
		*p.now = time.Now().Truncate(time.Minute).Add(time.Hour)
		p.report(t, *p.now)
		p.claim(t, at)
		answer, update := p.sendToDesk(t, "alice", "p1", "answer"), p.sendToDesk(t, "alice", "p3", "update")
		near, err := p.Send(t.Context(), "alice", bus.SendInput{To: "bob/desk", Content: "I go on then", Priority: "p3",
			ProceedAt: p.now.Add(12 * time.Minute).Format(time.RFC3339)})
		if err != nil || !strings.HasPrefix(near.Note, "goes now") {
			t.Fatalf("%q, %v", near.Note, err)
		}
		p.pass(t, bus.Coalesce)
		p.ack(t, p.claim(t, at, near.ID)) // without the tag, answer takes it along
		p.pass(t, 30*time.Minute)
		p.claim(t, at, answer.ID, update.ID)
	}
}

func TestAP1FromAnotherLeadTakesTheBundleAlong(t *testing.T) {
	for _, at := range atRest {
		for _, tag := range []string{"carol#boss=0", "carol#boss=10m", "chief=0"} {
			p := newBundled(t)
			report(t, p.Bus, "carol", "boss", "boss", bus.TierPush, *p.now)
			report(t, p.Bus, "carol", "aide", "aide", bus.TierPush, *p.now)
			if _, err := p.SetRole(t.Context(), "chief", "carol/boss"); err != nil {
				t.Fatal(err)
			}
			p.tag(t, "bob#desk=10m", tag)
			p.claim(t, at)
			write := func(session, priority string) bus.Message {
				t.Helper()
				m, err := p.Send(t.Context(), "carol", bus.SendInput{To: "bob/desk", Content: "text", Priority: priority, FromSession: session})
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			waiting, aide, news, plain := p.sendToDesk(t, "alice", "p1", "answer"), write("aide", "p1"), write("boss", "p3"), write("boss", "")
			p.pass(t, time.Minute)
			p.claim(t, at) // another chat of the same agent is no lead, and a lead must rank its letter p1
			urgent := write("boss", "p1")
			if strings.Contains(urgent.Note, "held") {
				t.Errorf("%s %s: %s", at, tag, urgent.Note)
			}
			p.pass(t, bus.Coalesce)
			p.ack(t, p.claim(t, at, waiting.ID, aide.ID, plain.ID, urgent.ID, news.ID))

			// Its own letters come as they come with 0. Otherwise they wait, but not those of bob's chat.
			report(t, p.Bus, "carol", "boss", "boss", bus.TierPush, *p.now)
			own := holdSend(t, p.Bus, "alice", bus.SendInput{To: "carol/boss", Content: "answer", Priority: "p1"})
			p.pass(t, time.Minute)
			report(t, p.Bus, "carol", "boss", "boss", bus.TierPush, *p.now)
			boss := bus.ReceiveInput{Agent: "carol", Session: "boss", Push: true, At: at}
			if strings.HasSuffix(tag, "=0") {
				holdClaim(t, p.Bus, boss, own.ID)
				continue
			}
			holdClaim(t, p.Bus, boss)
			m, err := p.Send(t.Context(), "bob", bus.SendInput{To: "carol/boss", Content: "urgent", Priority: "p1", FromSession: "desk"})
			if err != nil {
				t.Fatal(err)
			}
			p.pass(t, bus.Coalesce)
			holdClaim(t, p.Bus, boss, own.ID, m.ID)
		}
	}
}

func TestAFullBundleGoesBeforeItsTime(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=20m")
		p.claim(t, at)
		half := strings.Repeat("ก", bus.BundleFull/2) // three bytes each: characters count
		first, update := p.sendToDesk(t, "alice", "p1", half), p.sendToDesk(t, "alice", "p3", "update")
		p.pass(t, time.Minute)
		p.claim(t, at)
		last := p.sendToDesk(t, "carol", "p1", half)
		if strings.Contains(last.Note, "held") {
			t.Errorf("%s: %s", at, last.Note)
		}
		p.pass(t, bus.Coalesce)
		got := p.claim(t, at, first.ID, last.ID, update.ID)
		if got[0].Content != half || got[1].Content != half {
			t.Errorf("%s: a letter isn't whole", at)
		}
		p.ack(t, got)

		next := p.sendToDesk(t, "carol", "p1", "next") // the next one starts anew
		p.pass(t, 19*time.Minute)
		p.claim(t, at)
		p.pass(t, time.Minute)
		p.claim(t, at, next.ID)
	}
}

// A host gives letters back, or lets their claim run out, while it may still have them in its own queue.
func TestALetterHandedOutBeforeWaitsInNoOtherBundle(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		first := p.sendToDesk(t, "alice", "p1", "first")
		p.pass(t, 7*time.Minute)
		second := p.sendToDesk(t, "carol", "p1", "second")
		p.pass(t, 3*time.Minute)
		p.ack(t, p.claim(t, at, first.ID, second.ID)[:1])
		young := p.sendToDesk(t, "carol", "p1", "young")
		p.pass(t, 2*time.Minute+time.Second)
		p.ack(t, p.claim(t, at, second.ID))
		p.pass(t, 10*time.Minute)
		p.ack(t, p.claim(t, at, young.ID))

		// A p0 takes the others along; a host that shows only the p0 gives them back.
		answer := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, time.Minute)
		p.claim(t, at)
		stop := p.sendToDesk(t, "carol", "p0", "stop")
		p.pass(t, bus.Coalesce)
		p.ack(t, p.claim(t, at, stop.ID, answer.ID)[:1])
		p.pass(t, 2*time.Minute+time.Second)
		p.claim(t, at, answer.ID)
	}
}

func TestACheckAndAWaitOnAThreadTakeBundledLetters(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		awaited, other := p.sendToDesk(t, "alice", "p1", "answer"), p.sendToDesk(t, "carol", "p1", "other")
		p.pass(t, time.Minute)
		p.claim(t, at)
		for _, in := range []bus.ReceiveInput{
			{Agent: "bob", Session: "desk", Thread: awaited.ThreadID, Lease: time.Second},
			{Agent: "bob", Session: "desk", Thread: awaited.ThreadID, At: at, Push: true, Lease: time.Second},
		} {
			holdClaim(t, p.Bus, in, awaited.ID)
			p.pass(t, time.Second)
		}
		holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "bob", Session: "desk"}, awaited.ID, other.ID)
	}
}

func TestAFocusHoldWinsOverABundleThatIsDue(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		setHold(t, p.Bus, p.now.Add(25*time.Minute))
		m := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, 20*time.Minute)
		p.claim(t, at)
		if counts, err := p.UnreadCounts(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk"}); err != nil || counts.Urgent != 0 {
			t.Errorf("counted in the hold: %+v, %v", counts, err)
		}
		young := p.sendToDesk(t, "alice", "p1", "young")
		p.pass(t, 5*time.Minute)
		p.claim(t, at, m.ID, young.ID)
	}
}

func TestADueDigestTakesTheBundleAlong(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=30m")
		update := p.sendToDesk(t, "alice", "p3", "update")
		p.pass(t, 5*time.Minute)
		answer := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, 15*time.Minute-time.Millisecond)
		p.claim(t, at)
		p.pass(t, time.Millisecond)
		p.claim(t, at, answer.ID, update.ID)
	}
}

func TestInsideATurnOnlyUnrankedLettersWaitLongerThanWithoutATag(t *testing.T) {
	for _, tag := range [][]string{nil, {"bob#desk=30m"}, {"bob#desk=0"}} {
		p := newBundled(t, tag...)
		p.claim(t, bus.Midturn)
		answer := p.sendToDesk(t, "alice", "p1", "answer")
		unranked, owner := p.sendToDesk(t, "alice", "", "unranked"), p.sendToDesk(t, "me", "", "from the owner")
		p.pass(t, time.Minute)
		bundled := len(tag) == 1 && tag[0] == "bob#desk=30m"
		if bundled {
			p.ack(t, p.claim(t, bus.Midturn, owner.ID))
			if !strings.HasPrefix(unranked.Note, "held: bob takes its letters together, when its turn ends") {
				t.Errorf("an unranked letter reads %q", unranked.Note)
			}
		} else {
			p.ack(t, p.claim(t, bus.Midturn, unranked.ID, owner.ID))
		}
		p.pass(t, 31*time.Minute)
		p.claim(t, bus.Midturn) // due, but only the end of the turn or the valve lets it in
		p.pass(t, 8*time.Minute)
		if bundled {
			p.claim(t, bus.Midturn, answer.ID, unranked.ID)
		} else {
			p.claim(t, bus.Midturn, answer.ID)
		}
	}
}

func TestInsideATurnUnrankedLettersThatCannotWaitStillAppear(t *testing.T) {
	p := newBundled(t, "bob#desk=10m")
	*p.now = time.Now().Truncate(time.Minute).Add(time.Hour)
	p.report(t, *p.now)
	p.claim(t, bus.Midturn)
	near, err := p.Send(t.Context(), "alice", bus.SendInput{To: "bob/desk", Content: "I go on then", ProceedAt: p.now.Add(15 * time.Minute).Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	p.pass(t, bus.Coalesce)
	p.claim(t, bus.Midturn, near.ID)
	p.pass(t, 2*time.Minute+time.Second)
	p.ack(t, p.claim(t, bus.Midturn, near.ID)) // handed out before, its claim ran out

	full := p.sendToDesk(t, "alice", "", strings.Repeat("x", bus.BundleFull))
	if want := "held: sees this when its turn ends"; !strings.HasPrefix(full.Note, want) || full.Cost != "held" {
		t.Errorf("%s, %q; want %q", full.Cost, full.Note, want)
	}
	p.pass(t, bus.Coalesce)
	p.claim(t, bus.Midturn)
	p.claim(t, bus.Boundary, full.ID)
}

func TestOfTwoTagsTheShorterTimeCountsAndZeroIsTheShortest(t *testing.T) {
	for _, entries := range [][]string{{"lead=30m", "bob#desk=0"}, {"bob#desk=0", "lead=30m"}} {
		p := newBundled(t)
		if _, err := p.SetRole(t.Context(), "lead", "bob/desk"); err != nil {
			t.Fatal(err)
		}
		p.tag(t, entries...)
		m := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, bus.Coalesce)
		p.claim(t, bus.Turn, m.ID)
	}
}

func TestADueBundleWakesAWaitingClaim(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=1m")
		m := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, 20*time.Second)
		if _, wake, err := p.st.ClaimInbox(t.Context(), bus.ClaimFilter{Agent: "bob", Session: "desk", At: at, Digest: bus.DigestEvery, Bundle: time.Minute, Limit: 50}, *p.now); err != nil || wake != 40*time.Second {
			t.Errorf("%s: look again in %v, %v; want the 40 s that are left", at, wake, err)
		}
		began := time.Now()
		base := p.now.Add(40*time.Second - 400*time.Millisecond)
		p.Now = func() time.Time { return base.Add(time.Since(began)) }
		got, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: at, Wait: time.Minute})
		if waited := time.Since(began); err != nil || len(got) != 1 || got[0].ID != m.ID || waited < 400*time.Millisecond || waited > 30*time.Second { // a loaded machine is slow, but without a wake it is a minute
			t.Errorf("%s: got %v, %v after %v; want the letter after 0.4 s", at, got, err, waited)
		}
	}
}

func TestAStreamOfLettersArrivesEveryTenMinutes(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		sent, seen := map[string]time.Time{}, map[string]bool{}
		var deliveries []int
		poll := func(minute int) {
			t.Helper()
			got, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: at, Lease: 2 * time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) > 0 {
				deliveries = append(deliveries, minute)
			}
			for _, m := range got {
				if waited := p.now.Sub(sent[m.ID]); seen[m.ID] || waited > 10*time.Minute {
					t.Errorf("%s: %s came again (%v) or after %v", at, m.ID, seen[m.ID], waited)
				}
				seen[m.ID] = true
			}
			p.ack(t, got)
		}
		for minute := range 75 {
			poll(minute)
			if minute < 60 {
				sent[p.sendToDesk(t, []string{"alice", "carol"}[minute%2], "p1", "answer").ID] = *p.now
			}
			p.pass(t, time.Minute)
		}
		if len(seen) != 60 || !slices.Equal(deliveries, []int{10, 20, 30, 40, 50, 60}) {
			t.Errorf("%s: %d of 60 letters, delivered at %v", at, len(seen), deliveries)
		}
	}
}

func TestTheCountOfUrgentLettersLeavesOutABundleThatIsNotDue(t *testing.T) {
	p := newBundled(t, "bob#desk=10m")
	count := func(when string, want int) {
		t.Helper()
		got, err := p.UnreadCounts(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk"})
		if err != nil || got.Urgent != want {
			t.Errorf("%s: %+v, %v; want %d urgent", when, got, err, want)
		}
	}
	p.sendToDesk(t, "alice", "p1", "answer")
	p.sendToDesk(t, "alice", "", "unranked")
	count("for a client that never said where its turn is", 2) // no bundle holds them there
	p.claim(t, bus.Turn)
	count("waiting", 0)
	p.sendToDesk(t, "me", "", "from the owner")
	count("with the owner's", 1)
	p.pass(t, 10*time.Minute)
	count("due", 3)
	p.pass(t, -5*time.Minute)
	p.sendToDesk(t, "carol", "p0", "stop")
	count("with a p0", 4)
}

func TestTheSenderReadsWhenTheBundleGoes(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		p.pass(t, 20*time.Second)
		p.claim(t, at)
		p.sendToDesk(t, "alice", "p1", "first")
		p.pass(t, 4*time.Minute)
		// 10:20 after the full minute would be 10 past: rounded up, so that it isn't too early.
		want := "held: bob takes its letters together, about " + p.now.Add(6*time.Minute+40*time.Second).Local().Format("15:04") + "; p0 goes through"
		for _, priority := range []string{"p1", ""} {
			if m := p.sendToDesk(t, "carol", priority, "second"); !strings.HasPrefix(m.Note, want) || m.Cost != "held" {
				t.Errorf("%s %q: %s, %q; want %q", at, priority, m.Cost, m.Note, want)
			}
		}
		if m := p.sendToDesk(t, "carol", "p3", "update"); !strings.HasPrefix(m.Note, want) {
			t.Errorf("%s: a p3 that goes along reads %q, want %q", at, m.Note, want)
		}
		if m := p.sendToDesk(t, "me", "p1", "from the owner"); strings.Contains(m.Note, "together") {
			t.Errorf("%s: the owner reads %q", at, m.Note)
		}
		if m := p.sendToDesk(t, "carol", "p0", "stop"); strings.Contains(m.Note, "held") {
			t.Errorf("%s: a p0 reads %q", at, m.Note)
		}
	}
}

func TestAP3ReadsOfItsDigestWhenThatComesBeforeTheBundle(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=30m")
		p.claim(t, at)
		if m := p.sendToDesk(t, "carol", "p3", "alone"); !strings.HasPrefix(m.Note, "held until digest") {
			t.Errorf("%s: without a bundle %q", at, m.Note)
		}
		p.sendToDesk(t, "alice", "p1", "answer")
		if m := p.sendToDesk(t, "carol", "p3", "update"); !strings.HasPrefix(m.Note, "held until digest") {
			t.Errorf("%s: %q", at, m.Note)
		}
	}
}

func TestAP3ReadsOfAShorterDigestToo(t *testing.T) {
	p := newBundled(t, "bob#desk=15m")
	if _, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Turn, Digest: 10 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	p.sendToDesk(t, "alice", "p1", "answer")
	want := "held until digest, about " + p.now.Add(10*time.Minute).Local().Format("15:04")
	if m := p.sendToDesk(t, "carol", "p3", "update"); !strings.HasPrefix(m.Note, want) {
		t.Errorf("%q, want %q", m.Note, want)
	}
}

func TestInATurnTheSenderReadsThatTheTurnMustEndFirst(t *testing.T) {
	p := newBundled(t, "bob#desk=10m")
	p.claim(t, bus.Midturn)
	m := p.sendToDesk(t, "alice", "p1", "answer")
	want := "held: bob takes its letters together, when its turn ends but not before about " + p.now.Add(10*time.Minute).Local().Format("15:04")
	if !strings.HasPrefix(m.Note, want) || m.Cost != "held" {
		t.Errorf("%s, %q; want %q", m.Cost, m.Note, want)
	}
	p.pass(t, 10*time.Minute)
	if m := p.sendToDesk(t, "alice", "p1", "when it is due"); !strings.HasPrefix(m.Note, "held: sees this when its turn ends") {
		t.Errorf("once the bundle is due: %q", m.Note)
	}
}

func TestOnlyTheTaggedChatWaits(t *testing.T) {
	p := newBundled(t, "bob#desk=10m")
	report(t, p.Bus, "bob", "lab", "lab", bus.TierPush, *p.now)
	m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/lab", Content: "answer", Priority: "p1"})
	*p.now = p.now.Add(bus.Coalesce)
	holdClaim(t, p.Bus, bus.ReceiveInput{Agent: "bob", Session: "lab", Push: true, At: bus.Boundary}, m.ID)
}

func TestWaitingLettersGoByTheNewRuleOnceTheTagChanges(t *testing.T) {
	for _, at := range atRest {
		for _, entries := range [][]string{nil, {"bob#desk=5m"}, {"lead=5m"}, {"lead=30m", "bob#desk=5m"}} {
			p := newBundled(t, "bob#desk=20m")
			if _, err := p.SetRole(t.Context(), "lead", "bob/desk"); err != nil {
				t.Fatal(err)
			}
			m := p.sendToDesk(t, "alice", "p1", "answer")
			p.pass(t, 6*time.Minute)
			p.claim(t, at)
			p.tag(t, entries...)
			p.claim(t, at, m.ID)
		}
	}
}

func TestATagOfARoleFollowsItsHolder(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t)
		report(t, p.Bus, "bob", "lab", "lab", bus.TierPush, *p.now)
		role := func(address string) {
			t.Helper()
			if _, err := p.SetRole(t.Context(), "lead", address); err != nil {
				t.Fatal(err)
			}
		}
		role("bob/desk")
		p.tag(t, "@lead=10m")
		old := p.sendToDesk(t, "alice", "p1", "to the old holder")
		p.pass(t, time.Minute)
		p.claim(t, at)
		role("bob/lab")
		p.claim(t, at, old.ID)

		m := holdSend(t, p.Bus, "alice", bus.SendInput{To: "bob/lab", Content: "to the new holder", Priority: "p1"})
		lab := bus.ReceiveInput{Agent: "bob", Session: "lab", Push: true, At: at}
		*p.now = p.now.Add(time.Minute)
		holdClaim(t, p.Bus, lab)
		if err := p.RemoveRole(t.Context(), "lead"); err != nil {
			t.Fatal(err)
		}
		holdClaim(t, p.Bus, lab, m.ID)
	}
}

func TestABundleSurvivesARestart(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		m := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, 5*time.Minute)
		p.claim(t, at)
		again := bus.New(p.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
		again.Now = p.Now
		p.Bus = again
		p.claim(t, at)
		p.pass(t, 5*time.Minute)
		p.claim(t, at, m.ID)
	}
}

func TestAClockSetBackDoesNotKeepABundle(t *testing.T) {
	for _, at := range atRest {
		p := newBundled(t, "bob#desk=10m")
		m := p.sendToDesk(t, "alice", "p1", "answer")
		p.pass(t, -2*time.Hour)
		p.claim(t, at) // like any letter from the future, it waits ten seconds for others
		p.pass(t, bus.CoalesceMax)
		p.claim(t, at, m.ID)
	}
}

func TestASettingThatNobodyCanReadStopsNoMail(t *testing.T) {
	p := newBundled(t)
	if err := p.st.SetState(t.Context(), bus.BundleKey, "bob#desk=soon"); err != nil {
		t.Fatal(err)
	}
	m := p.sendToDesk(t, "alice", "p1", "answer")
	p.pass(t, bus.Coalesce)
	p.claim(t, bus.Boundary, m.ID)
}

// Senders hear of a letter that nobody reads, of one whose session closed and
// of one that no turn answered at the same minute as without a tag.
func TestNoticesAboutALetterDoNotDependOnABundle(t *testing.T) {
	story := func(reads bool, entries ...string) (told []string) {
		p := newBundled(t, entries...)
		p.QuietFor = -1
		report(t, p.Bus, "alice", "home", "home", bus.TierPull, *p.now)
		if _, err := p.Send(t.Context(), "alice", bus.SendInput{To: "bob/desk", Content: "Which one?", Kind: "question", Priority: "p1", FromSession: "home"}); err != nil {
			t.Fatal(err)
		}
		for minute := 5; minute <= 100; minute += 5 {
			report(t, p.Bus, "alice", "home", "home", bus.TierPull, *p.now)
			if minute == 80 {
				if err := p.EndSession(t.Context(), "bob", "desk"); err != nil {
					t.Fatal(err)
				}
			}
			if *p.now = p.now.Add(5 * time.Minute); minute < 80 {
				p.report(t, *p.now)
			}
			at := bus.Midturn // a turn that starts at once and ends after minute 30
			if minute > 30 {
				at = bus.Boundary
			}
			if reads && minute < 80 {
				got, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: at, Lease: time.Minute})
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range got {
					if err := p.AckUnanswered(t.Context(), "bob", m.ID, "silent"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := p.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, err := p.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "alice", Session: "home"})
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range got {
				told = append(told, fmt.Sprintf("%d %s", minute, m.Meta["notice"]))
			}
		}
		return told
	}
	for _, c := range []struct {
		reads bool
		want  []string
	}{{true, []string{"35 not_answered"}}, {false, []string{"65 unread", "80 held"}}} {
		for _, entries := range [][]string{nil, {"bob#desk=30m"}} {
			if got := story(c.reads, entries...); !slices.Equal(got, c.want) {
				t.Errorf("reads %v, tag %v: told %v, want %v", c.reads, entries, got, c.want)
			}
		}
	}
}

func TestTheOwnersListOfBundlesIsChecked(t *testing.T) {
	p := newBundled(t)
	report(t, p.Bus, "bob", "lab", "twin", bus.TierPush, *p.now)
	report(t, p.Bus, "bob", "den", "twin", bus.TierPush, *p.now)
	if _, err := p.SetRole(t.Context(), "lead", "bob/desk"); err != nil {
		t.Fatal(err)
	}
	for entries, want := range map[string]string{
		"lead=10m":                    "lead=10m",
		"bob/desk=1m lead=30m":        "bob#desk=1m lead=30m",
		"bob#desk=90s":                "bob#desk=90s",
		"lead=10m bob#desk=0":         "lead=10m bob#desk=0",
		"bob/twin#lab=5m bob#den=10m": "bob#lab=5m bob#den=10m",
	} {
		if got, err := p.BundleSetting(t.Context(), strings.Fields(entries)); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", entries, got, err, want)
		}
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("r%d=10m", i)
	}
	for entries, want := range map[string]string{
		"lead":                     "such as lead=10m",
		"lead=ten":                 "such as lead=10m",
		"lead=59s":                 "from 1m to 30m",
		"lead=31m":                 "from 1m to 30m",
		"lead=5m @lead=10m":        "name lead once",
		"bob/desk=5m bob#desk=10m": "name bob#desk once",
		"nobody=10m":               "there is no role @nobody",
		"bob/twin=10m":             "several running sessions",
		"bob/gone=10m":             "no running session",
		"zoe#desk=10m":             "no agent of zoe/desk",
		"bob/desk@far=10m":         "no agent of bob/desk@far",
		strings.Join(many, " "):    "at most 20",
	} {
		if got, err := p.BundleSetting(t.Context(), strings.Fields(entries)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40s: %q, %v; want an error with %q", entries, got, err, want)
		}
	}
}
