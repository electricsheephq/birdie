package bus_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

const fyiLimit = 4 * time.Hour

// fyiInbox is bob's session "desk" with fyi_wait set, or off when wait is empty.
type fyiInbox struct {
	priorityInbox
	st *store.SQLite
}

func newFYIInbox(t *testing.T, wait string) fyiInbox {
	t.Helper()
	b, st := newBus(t)
	for _, name := range []string{"alice", "bob", "carol", "dora", "eva", "me"} {
		addAgent(t, st, name, nil)
	}
	now := time.Now().Truncate(time.Millisecond)
	b.Now = func() time.Time { return now }
	b.LoopLimit = -1
	in := fyiInbox{priorityInbox{b, &now}, st}
	in.set(t, "fyi_wait", wait)
	in.report(t, now)
	return in
}

func (p fyiInbox) set(t *testing.T, key, value string) {
	t.Helper()
	if err := p.st.SetAgentConfig(context.Background(), "bob", key, value); err != nil {
		t.Fatal(err)
	}
}

// beat reports the session as running without any activity.
func (p fyiInbox) beat(t *testing.T) {
	t.Helper()
	p.report(t, p.now.Add(-24*time.Hour))
}

func (p fyiInbox) post(t *testing.T, from string, in bus.SendInput) bus.Message {
	t.Helper()
	if in.To == "" {
		p.beat(t)
		in.To = "bob/desk"
	}
	if in.Priority == "" {
		in.Priority = "p3"
	}
	if in.Content == "" {
		in.Content = "update"
	}
	m, err := p.Send(context.Background(), from, in)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (p fyiInbox) fyi(t *testing.T) bus.Message {
	t.Helper()
	return p.post(t, "alice", bus.SendInput{Kind: "fyi"})
}

func (p fyiInbox) result(t *testing.T) bus.Message {
	t.Helper()
	return p.post(t, "carol", bus.SendInput{Kind: "result", Content: "result"})
}

// after moves the clock and keeps the session active.
func (p fyiInbox) after(t *testing.T, d time.Duration) {
	t.Helper()
	*p.now = p.now.Add(d)
	p.report(t, *p.now)
}

// Boundary is an idle Claude Code session, Turn a Hermes conversation: at both, a claim starts a turn.
func eachIdleHost(t *testing.T, test func(t *testing.T, at string)) {
	for _, at := range []string{bus.Boundary, bus.Turn} {
		t.Run(at, func(t *testing.T) { test(t, at) })
	}
}

func TestAnFYIWaitsAndGoesAlongWithTheNextDigest(t *testing.T) {
	eachIdleHost(t, func(t *testing.T, at string) {
		p := newFYIInbox(t, "4h")
		fyi := p.fyi(t)
		p.after(t, bus.DigestEvery)
		p.claim(t, at)
		status := p.post(t, "alice", bus.SendInput{Kind: "status", State: "ok"})
		p.after(t, 40*time.Minute)
		p.claim(t, at)
		result := p.result(t)
		p.after(t, bus.DigestEvery-time.Millisecond)
		p.claim(t, at)
		p.after(t, time.Millisecond)
		p.claim(t, at, result.ID, fyi.ID, status.ID)
	})
}

func TestAnFYIStartsItsOwnDigestAtItsLimit(t *testing.T) {
	eachIdleHost(t, func(t *testing.T, at string) {
		for _, cold := range []bool{false, true} {
			t.Run(fmt.Sprintf("cold %t", cold), func(t *testing.T) {
				p := newFYIInbox(t, "4h")
				first := p.fyi(t)
				p.after(t, bus.DigestEvery)
				p.claim(t, at)
				*p.now = p.now.Add(fyiLimit - bus.DigestEvery - 25*time.Minute)
				second := p.fyi(t)
				// The second one's own digest is passed over just before the first one's limit. That
				// must not keep the first one longer.
				*p.now = p.now.Add(22 * time.Minute)
				if !cold {
					p.report(t, *p.now)
				}
				p.claim(t, at)
				*p.now = p.now.Add(3*time.Minute - time.Millisecond)
				if !cold {
					p.report(t, *p.now)
				}
				p.claim(t, at)
				*p.now = p.now.Add(time.Millisecond)
				p.claim(t, at, first.ID, second.ID)
			})
		}
	})
}

func TestAnFYIGoesAlongWithReadyMail(t *testing.T) {
	eachIdleHost(t, func(t *testing.T, at string) {
		for _, priority := range []string{"p0", "p1"} {
			p := newFYIInbox(t, "4h")
			fyi := p.fyi(t)
			p.after(t, bus.DigestEvery)
			p.claim(t, at)
			p.after(t, time.Minute)
			ready := p.post(t, "carol", bus.SendInput{Priority: priority, Content: "act"})
			p.after(t, bus.Coalesce)
			p.claim(t, at, ready.ID, fyi.ID)
		}
	})
	t.Run("a p0 in a running turn", func(t *testing.T) {
		p := newFYIInbox(t, "4h")
		fyi := p.fyi(t)
		p.after(t, time.Minute)
		ready := p.post(t, "carol", bus.SendInput{Priority: "p0", Content: "stop"})
		p.after(t, bus.Coalesce)
		p.claim(t, bus.Midturn, ready.ID, fyi.ID)
	})
}

func TestMailThatMayNeedSomethingNeverWaitsForOtherMail(t *testing.T) {
	for name, send := range map[string]func(t *testing.T, p fyiInbox) bus.Message{
		"a question": func(t *testing.T, p fyiInbox) bus.Message {
			return p.post(t, "alice", bus.SendInput{Kind: "fyi", Content: bus.ClarifyMarker + " Which?"})
		},
		"a deadline": func(t *testing.T, p fyiInbox) bus.Message {
			return p.post(t, "alice", bus.SendInput{Kind: "fyi", ProceedAt: p.now.Add(2 * time.Hour).Format(time.RFC3339)})
		},
		"a wanted result": func(t *testing.T, p fyiInbox) bus.Message {
			return p.post(t, "alice", bus.SendInput{Kind: "fyi", Meta: map[string]string{"wanted": "a review"}})
		},
		"blocked": func(t *testing.T, p fyiInbox) bus.Message {
			return p.post(t, "alice", bus.SendInput{Kind: "status", State: "blocked"})
		},
		"failing": func(t *testing.T, p fyiInbox) bus.Message {
			return p.post(t, "alice", bus.SendInput{Kind: "status", State: "failing"})
		},
		"a result": func(t *testing.T, p fyiInbox) bus.Message { return p.result(t) },
		"no kind":  func(t *testing.T, p fyiInbox) bus.Message { return p.post(t, "alice", bus.SendInput{}) },
		"a guessed kind": func(t *testing.T, p fyiInbox) bus.Message {
			m := p.post(t, "alice", bus.SendInput{Content: "FYI: the build is green"})
			if m.Meta["kind"] != "fyi" || m.Meta["kind_source"] != "prefix" {
				t.Fatalf("meta = %v, want a guessed fyi", m.Meta)
			}
			return m
		},
		"an owner's fyi": func(t *testing.T, p fyiInbox) bus.Message { return p.post(t, "eva", bus.SendInput{Kind: "fyi"}) },
		"the user's fyi": func(t *testing.T, p fyiInbox) bus.Message { return p.post(t, "me", bus.SendInput{Kind: "fyi"}) },
		"a ring from the board": func(t *testing.T, p fyiInbox) bus.Message {
			return p.post(t, "alice", bus.SendInput{Kind: "fyi", Meta: map[string]string{bus.BoardRingKey: "1"}})
		},
		"birdie's notice": func(t *testing.T, p fyiInbox) bus.Message {
			m := bus.Message{ID: "notice", ThreadID: "t", From: bus.SystemSender, To: "bob", ToSession: "desk", Content: "notice",
				Priority: "p3", Status: bus.StatusQueued, CreatedAt: *p.now, Meta: map[string]string{"notice": "held", "kind": "fyi"}}
			if err := p.st.InsertMessage(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			return m
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachIdleHost(t, func(t *testing.T, at string) {
				p := newFYIInbox(t, "4h")
				p.set(t, "reply_lift", "off") // so a question stays p3
				earlier := p.fyi(t)
				p.after(t, 10*time.Minute)
				m := send(t, p)
				// Today it goes with the digest that the earlier fyi starts, so it still does.
				p.after(t, 10*time.Minute-time.Millisecond)
				p.claim(t, at)
				p.after(t, time.Millisecond)
				p.claim(t, at, m.ID, earlier.ID)
			})
		})
	}
}

// Everything but the waiting mail is handed over at the very moment it is with fyi_wait off.
func TestOtherMailKeepsItsTimesWhileFYIsWait(t *testing.T) {
	const minutes = 9 * 60
	eachIdleHost(t, func(t *testing.T, at string) {
		saved := 0
		for seed := range uint64(4) {
			r := rand.New(rand.NewPCG(seed, 7))
			kinds := []string{"fyi", "fyi", "fyi", "status", "result", "none", "p1"}
			if seed%2 == 0 {
				kinds = append(kinds, "p0", "unranked")
			}
			mail := make(map[int]string)
			for m := r.IntN(30); m < minutes-60; m += 1 + r.IntN(45) {
				mail[m] = kinds[r.IntN(len(kinds))]
			}
			busy := make([]bool, minutes) // the user has a turn running
			for m := r.IntN(120); m < minutes; m += 60 + r.IntN(150) {
				for i := range min(1+r.IntN(130), minutes-m) {
					busy[m+i] = true
				}
			}
			run := func(wait string) (got map[int]int, wakes int) {
				p := newFYIInbox(t, wait)
				if seed%2 == 1 {
					p.set(t, "triage", "on")
				}
				var ownerAt time.Time
				got = make(map[int]int)
				sent := make(map[string]int)
				for m := range minutes {
					*p.now = p.now.Add(time.Minute)
					if kind := mail[m]; kind != "" {
						in := bus.SendInput{To: "bob/desk", Priority: "p3", Content: "x", Kind: kind}
						switch kind {
						case "none":
							in.Kind = ""
						case "p0", "p1":
							in.Kind, in.Priority = "", kind
						case "unranked":
							in.Kind, in.Priority = "", ""
						}
						p.beat(t)
						sentMail, err := p.Send(context.Background(), "alice", in)
						if err != nil {
							t.Fatal(err)
						}
						sent[sentMail.ID] = m
						continue // it settles until the next minute
					}
					if m%5 != 0 && mail[m-1] == "" {
						continue // looking every five minutes is enough, and faster
					}
					position := at
					if busy[m] {
						ownerAt = *p.now
						p.report(t, *p.now)
						if at == bus.Boundary {
							position = bus.Midturn
						}
					}
					msgs, err := p.ReceiveFor(context.Background(), bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: position, Lease: time.Minute,
						Triage: true, OwnerAt: ownerAt, OwnerBusy: busy[m]})
					if err != nil {
						t.Fatal(err)
					}
					waited := 0
					for _, msg := range msgs {
						got[sent[msg.ID]] = m
						if kind := mail[sent[msg.ID]]; kind == "fyi" || kind == "status" {
							waited++
						}
					}
					p.ack(t, msgs)
					if len(msgs) > 0 && position != bus.Midturn {
						wakes++
						p.report(t, *p.now)
						if wait != "" && waited == len(msgs) {
							t.Errorf("seed %d, minute %d: %d waiting messages started a turn", seed, m, waited)
						}
					}
				}
				return got, wakes
			}
			off, offWakes := run("")
			on, onWakes := run("12h")
			for m, kind := range mail {
				if kind == "fyi" || kind == "status" {
					continue
				}
				if off[m] != on[m] || on[m] == 0 {
					t.Errorf("seed %d: %s sent at minute %d came at %d, with fyi_wait off at %d", seed, kind, m, on[m], off[m])
				}
			}
			if onWakes > offWakes {
				t.Errorf("seed %d: %d wake-ups, with fyi_wait off %d", seed, onWakes, offWakes)
			}
			saved += offWakes - onWakes
		}
		if saved == 0 {
			t.Error("the schedules saved no wake-up, so they prove nothing")
		}
		t.Logf("%d wake-ups saved", saved)
	})
}

func TestALongTurnTakesAWaitingFYIWithoutDelayingAnAnswer(t *testing.T) {
	p := newFYIInbox(t, "4h")
	fyi := p.fyi(t)
	p.after(t, bus.DigestEvery)
	p.claim(t, bus.Boundary) // passed over; then a long turn starts
	p.after(t, 15*time.Minute)
	first := p.post(t, "carol", bus.SendInput{Priority: "p1", Content: "first answer"})
	p.after(t, bus.Valve-15*time.Minute-time.Millisecond)
	p.claim(t, bus.Midturn)
	p.after(t, time.Millisecond)
	p.ack(t, p.claim(t, bus.Midturn, fyi.ID))
	p.after(t, time.Minute)
	second := p.post(t, "carol", bus.SendInput{Priority: "p1", Content: "second answer"})
	p.after(t, 14*time.Minute-time.Millisecond)
	p.claim(t, bus.Midturn)
	p.after(t, time.Millisecond)
	p.claim(t, bus.Midturn, first.ID, second.ID)
}

func TestAnFYISentInALongTurnStillComesWithinFortyMinutes(t *testing.T) {
	p := newFYIInbox(t, "4h")
	fyi := p.fyi(t)
	p.after(t, bus.Valve-time.Millisecond)
	p.claim(t, bus.Midturn)
	p.after(t, time.Millisecond)
	p.claim(t, bus.Midturn, fyi.ID)
}

func TestWaitingFYIsLeaveOtherMailItsRoomInTheDigest(t *testing.T) {
	eachIdleHost(t, func(t *testing.T, at string) {
		p := newFYIInbox(t, "4h")
		var waiting []string
		for range 4 {
			m := p.post(t, "alice", bus.SendInput{Kind: "fyi", Content: strings.Repeat("a", 20<<10)})
			waiting = append(waiting, m.ID)
			p.after(t, bus.DigestEvery)
			p.claim(t, at)
		}
		result := p.post(t, "carol", bus.SendInput{Kind: "result", Content: strings.Repeat("b", 40<<10)})
		p.after(t, bus.DigestEvery)
		p.ack(t, p.claim(t, at, result.ID, waiting[0]))
		// What didn't fit goes on waiting, and the first limit still holds.
		p.after(t, time.Hour)
		p.claim(t, at)
		p.after(t, fyiLimit-time.Hour-4*bus.DigestEvery)
		p.claim(t, at, waiting[1:]...)
	})
}

func TestAWaitingFYISurvivesARestartAMoveAndAStop(t *testing.T) {
	eachIdleHost(t, func(t *testing.T, at string) {
		ctx := context.Background()
		p := newFYIInbox(t, "4h")
		fyi := p.fyi(t)
		p.after(t, bus.DigestEvery)
		p.claim(t, at)

		restarted := bus.New(p.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
		restarted.Now = p.Now
		p.Bus = restarted
		p.after(t, time.Minute)
		p.claim(t, at)

		// The same conversation under its real id, as after a bridge learns it.
		if err := p.ReportSession(ctx, "bob", "real", bus.SessionInput{Tier: bus.TierPush, ActiveAt: *p.now, Replaces: "desk"}); err != nil {
			t.Fatal(err)
		}
		claim := func(want ...string) {
			t.Helper()
			msgs, err := p.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bob", Session: "real", Push: true, At: at, Lease: time.Minute})
			var ids []string
			for _, m := range msgs {
				ids = append(ids, m.ID)
			}
			if err != nil || !slices.Equal(ids, want) {
				t.Fatalf("claim = %v, %v; want %v", ids, err, want)
			}
		}
		claim()

		// It ends and comes back after the limit.
		if err := p.EndSession(ctx, "bob", "real"); err != nil {
			t.Fatal(err)
		}
		*p.now = p.now.Add(fyiLimit)
		if err := p.ReportSession(ctx, "bob", "real", bus.SessionInput{Tier: bus.TierPush, ActiveAt: *p.now}); err != nil {
			t.Fatal(err)
		}
		claim(fyi.ID)
	})
}

func TestAskingForMailShowsAWaitingFYIAtOnce(t *testing.T) {
	for name, in := range map[string]bus.ReceiveInput{
		"check_inbox":     {Agent: "bob", Session: "desk"},
		"wait_for_reply":  {Agent: "bob", Session: "desk", Thread: "talk"},
		"an older bridge": {Agent: "bob", Session: "desk", Push: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newFYIInbox(t, "4h")
			fyi := p.post(t, "alice", bus.SendInput{Kind: "fyi", ThreadID: "talk"})
			p.after(t, bus.DigestEvery)
			p.claim(t, bus.Boundary)
			if n, err := p.Unread(context.Background(), bus.ReceiveInput{Agent: "bob", Session: "desk"}); err != nil || n != 1 {
				t.Errorf("unread = %d, %v; want 1", n, err)
			}
			msgs, err := p.ReceiveFor(context.Background(), in)
			if err != nil || len(msgs) != 1 || msgs[0].ID != fyi.ID {
				t.Fatalf("got %v, %v; want the waiting message", msgs, err)
			}
		})
	}
}

func TestTheEndOfAnInboxHoldDoesNotReleaseOnlyFYIs(t *testing.T) {
	eachIdleHost(t, func(t *testing.T, at string) {
		p := newFYIInbox(t, "4h")
		hold := func() {
			t.Helper()
			if _, err := p.SetHold(context.Background(), "bob", "desk", p.now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		hold()
		fyi := p.fyi(t)
		p.after(t, time.Hour)
		p.claim(t, at)
		hold()
		result := p.result(t)
		p.after(t, time.Hour)
		p.claim(t, at, result.ID, fyi.ID)
	})
}

func TestAnotherRecipientsDigestDoesNotRestartTheClockOfWaitingFYIs(t *testing.T) {
	p := newFYIInbox(t, "4h")
	fyi := p.fyi(t)
	p.after(t, bus.DigestEvery)
	p.claim(t, bus.Boundary)
	*p.now = p.now.Add(time.Hour) // bob is idle, so a p3 goes to it at once
	p.post(t, "alice", bus.SendInput{To: "dora", Content: "other"})
	*p.now = p.now.Add(bus.DigestEvery)
	if msgs, err := p.ReceiveFor(context.Background(), bus.ReceiveInput{Agent: "dora", Session: "x", At: bus.Boundary}); err != nil || len(msgs) != 0 {
		t.Fatalf("dora/x got %v, %v", msgs, err)
	}
	if err := p.ReportSession(context.Background(), "dora", "x", bus.SessionInput{Tier: bus.TierPush, ActiveAt: *p.now}); err != nil {
		t.Fatal(err)
	}
	if msgs, err := p.ReceiveFor(context.Background(), bus.ReceiveInput{Agent: "dora", Session: "x", Push: true, At: bus.Boundary}); err != nil || len(msgs) != 1 {
		t.Fatalf("dora/x got %v, %v; want its digest", msgs, err)
	}
	p.claim(t, bus.Boundary)
	result := p.result(t)
	*p.now = p.now.Add(bus.Coalesce)
	p.claim(t, bus.Boundary, result.ID, fyi.ID)
}

func TestMailJustAfterAnFYIToAnIdleSessionGoesWithItAsAlways(t *testing.T) {
	for _, wait := range []string{"", "4h"} {
		p := newFYIInbox(t, wait)
		*p.now = p.now.Add(time.Hour) // idle: birdie holds no p3 for it
		fyi := p.fyi(t)
		p.claim(t, bus.Boundary)
		*p.now = p.now.Add(time.Second)
		result := p.result(t)
		*p.now = p.now.Add(bus.Coalesce)
		want := []string{fyi.ID, result.ID}
		if wait != "" {
			slices.Reverse(want)
		}
		p.claim(t, bus.Boundary, want...)
	}
}

func TestTurningFYIWaitOffLeavesNothingBehind(t *testing.T) {
	p := newFYIInbox(t, "4h")
	fyi := p.fyi(t)
	p.after(t, bus.DigestEvery)
	p.claim(t, bus.Boundary)
	p.set(t, "fyi_wait", "off")
	p.claim(t, bus.Boundary, fyi.ID)
}

func TestANamedFYIWaitOverridesTheAgents(t *testing.T) {
	for _, tc := range []struct {
		agent, named string
		waits        bool
	}{{"", "4h", true}, {"4h", "off", false}, {"4h", "", true}, {"13h", "", false}, {"nonsense", "", false}} {
		p := newFYIInbox(t, tc.agent)
		p.set(t, "fyi_wait:work", tc.named)
		if err := p.ReportSession(context.Background(), "bob", "desk", bus.SessionInput{Name: "work", Tier: bus.TierPush, ActiveAt: *p.now}); err != nil {
			t.Fatal(err)
		}
		fyi := p.post(t, "alice", bus.SendInput{To: "bob/work", Kind: "fyi"})
		*p.now = p.now.Add(bus.DigestEvery)
		var want []string
		if !tc.waits {
			want = []string{fyi.ID}
		}
		p.claim(t, bus.Boundary, want...)
	}
}

func TestTheSenderOfAWaitingFYIIsToldWhenItGoes(t *testing.T) {
	ctx := context.Background()
	for _, at := range []string{bus.Boundary, bus.Midturn, bus.Turn} {
		for _, cold := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, cold %t", at, cold), func(t *testing.T) {
				p := newFYIInbox(t, "4h")
				p.claim(t, at)
				if cold {
					*p.now = p.now.Add(2 * time.Hour)
					if err := p.ReportSession(ctx, "bob", "desk", bus.SessionInput{Tier: bus.TierPush, ActiveAt: p.now.Add(-2 * time.Hour)}); err != nil {
						t.Fatal(err)
					}
				}
				m := p.post(t, "alice", bus.SendInput{Kind: "fyi", FromSession: "a"})
				want := "held: it needs no reply, so it waits and goes along with other mail, at the latest about " +
					p.now.Add(fyiLimit).Local().Format("15:04")
				if m.Note != want || m.Cost != "held" {
					t.Errorf("note = %q (%s), want %q (held)", m.Note, m.Cost, want)
				}
				*p.now = p.now.Add(30 * time.Minute)
				if at != bus.Midturn {
					p.claim(t, at)
				}
				if err := p.ReportSession(ctx, "bob", "desk", bus.SessionInput{Tier: bus.TierPush, ActiveAt: p.now.Add(-2 * time.Hour)}); err != nil {
					t.Fatal(err)
				}
				sent, err := p.Sent(ctx, "alice", "a", p.now.Add(-time.Hour), false, 10)
				if err != nil || len(sent) != 1 || sent[0].Receipt == nil {
					t.Fatalf("sent = %v, %v", sent, err)
				}
				if r := sent[0].Receipt; r.State != "held" || r.Note != want || !r.DeliveredAt.IsZero() {
					t.Errorf("receipt = %+v, want held with the same note", r)
				}
				// Ready mail takes it along, so then the note says that it goes now.
				p.post(t, "carol", bus.SendInput{Priority: "p0", Content: "stop"})
				if late := p.fyi(t); !strings.HasPrefix(late.Note, "goes now") {
					t.Errorf("note beside a p0 = %q", late.Note)
				}
			})
		}
	}
}

func TestADeadlineOnAnFYIIsNotShownAsDeliveredWhileItIsHeld(t *testing.T) {
	ctx := context.Background()
	p := newFYIInbox(t, "4h")
	p.claim(t, bus.Boundary)
	p.fyi(t)
	deadline := p.now.Add(35 * time.Minute)
	m := p.post(t, "alice", bus.SendInput{Kind: "fyi", FromSession: "a", ProceedAt: deadline.Format(time.RFC3339)})
	if want := "held until digest, about " + p.now.Add(bus.DigestEvery).Local().Format("15:04"); !strings.HasPrefix(m.Note, want) {
		t.Errorf("note = %q, want %q", m.Note, want)
	}
	receipt := func() *bus.Receipt {
		t.Helper()
		sent, err := p.Sent(ctx, "alice", "a", p.now.Add(-time.Hour), false, 10)
		if err != nil || len(sent) != 1 {
			t.Fatalf("sent = %v, %v", sent, err)
		}
		return sent[0].Receipt
	}
	if r := receipt(); r.State != "held" || !strings.HasPrefix(r.Deadline, "open until") {
		t.Errorf("receipt while held = %+v", r)
	}
	p.after(t, 40*time.Minute) // nobody took it: the deadline passed
	if r := receipt(); r.State == "delivered" || r.Deadline != "passed, not delivered in time" {
		t.Errorf("receipt after the deadline = %+v", r)
	}
}

type countingStore struct {
	*store.SQLite
	claims atomic.Int32
}

func (s *countingStore) ClaimInbox(ctx context.Context, f bus.ClaimFilter, now time.Time) ([]bus.Message, time.Duration, error) {
	s.claims.Add(1)
	return s.SQLite.ClaimInbox(ctx, f, now)
}

func TestAPollWithOnlyWaitingFYIsSleepsUntilItsEnd(t *testing.T) {
	p := newFYIInbox(t, "4h")
	p.fyi(t)
	st := &countingStore{SQLite: p.st}
	b := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	*p.now = p.now.Add(bus.DigestEvery)
	b.Now = p.Now
	for range 2 { // the poll that passes the digest over, and a later one
		st.claims.Store(0)
		start := time.Now()
		msgs, err := b.ReceiveFor(context.Background(), bus.ReceiveInput{Agent: "bob", Session: "desk", Push: true, At: bus.Boundary, Wait: 300 * time.Millisecond})
		if err != nil || len(msgs) != 0 || time.Since(start) < 300*time.Millisecond {
			t.Fatalf("got %v, %v after %v; want nothing at the end of the poll", msgs, err, time.Since(start))
		}
		if n := st.claims.Load(); n != 2 { // one at the start, one at the end, as for an empty inbox
			t.Errorf("the poll looked %d times, want 2", n)
		}
	}
}
