package bus_test

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestSendRejectsInvalidKindAndState(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "bob", nil)
	ctx := context.Background()
	for _, tc := range []struct{ kind, state string }{
		{"unknown", ""}, {"status", "unknown"}, {"fyi", "ok"}, {"", "running"},
	} {
		_, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Kind: tc.kind, State: tc.state, Content: "status: update"})
		if !errors.Is(err, bus.ErrInvalid) {
			t.Errorf("%q / %q: %v, want ErrInvalid", tc.kind, tc.state, err)
		}
	}
	for _, state := range []string{"", "ok", "running", "blocked", "failing", "done"} {
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Kind: "status", State: state, Content: "update"})
		if err != nil || m.Meta["state"] != state {
			t.Errorf("state %q: %+v, %v", state, m, err)
		}
	}
}

func TestKindPrefixesAndShadowRoutes(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "bob", nil)
	b.LoopLimit = -1
	for _, tc := range []struct{ input, body, priority, kind, source, route string }{
		{"", "decision: x", "", "decision", "prefix", "turn"},
		{"", " Question - x", "", "question", "prefix", "turn"},
		{"", "FYI: x", "", "fyi", "prefix", "digest"},
		{"", "incident — x", "", "incident", "prefix", "turn"},
		{"", "Results are in", "", "", "none", "digest"},
		{"", "statusbar broke", "", "", "none", "digest"},
		{"decision", "FYI: x", "", "decision", "sender", "turn"},
		{"question", "x", "", "question", "sender", "turn"},
		{"incident", "x", "", "incident", "sender", "turn"},
		{"result", "x", "", "result", "sender", "turn"},
		{"fyi", "x", "", "fyi", "sender", "digest"},
		{"status", "x", "", "status", "sender", "digest"},
		{"ack", "x", "", "ack", "sender", "stored"},
		{"ack", "x", "p0", "ack", "sender", "now"},
		{"", "x", "p0", "", "none", "now"},
	} {
		ctx := context.Background()
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Kind: tc.input, Priority: tc.priority, Content: tc.body})
		if err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetMessage(ctx, m.ID)
		if err != nil || stored.Meta["kind"] != tc.kind || stored.Meta["kind_source"] != tc.source || stored.Meta["route"] != tc.route {
			t.Errorf("%+v: metadata = %v, %v", tc, stored.Meta, err)
		}
	}
}

func TestKindWarningsRespectTheRecipientAndClient(t *testing.T) {
	b, st := newBus(t)
	for _, name := range []string{"alice", "bob", "carol"} {
		addAgent(t, st, name, nil)
	}
	ctx := context.Background()
	send := func(from string, in bus.SendInput) bus.Message {
		t.Helper()
		m, err := b.Send(ctx, from, in)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	parent := send("bob", bus.SendInput{To: "alice", Content: "request"})
	for _, tc := range []struct {
		input bus.SendInput
		want  string
	}{
		{bus.SendInput{Kind: "result", To: "bob", Content: "unsolicited", KindAware: true}, "result_not_answer"},
		{bus.SendInput{Kind: "result", To: "bob", Content: "unsolicited"}, "result_not_answer"},
		{bus.SendInput{Kind: "result", InReplyTo: parent.ID, Content: "answer", KindAware: true}, ""},
		{bus.SendInput{Kind: "result", ThreadID: parent.ThreadID, To: "bob", Content: "follow-up", KindAware: true}, ""},
		{bus.SendInput{Kind: "result", ThreadID: parent.ThreadID, To: "carol", Content: "follow-up", KindAware: true}, "result_not_answer"},
		{bus.SendInput{Kind: "result", InReplyTo: parent.ID, To: "carol", Content: "answer", KindAware: true}, "result_not_answer"},
		{bus.SendInput{Kind: "ack", To: "bob", Content: bus.ClarifyMarker + " Which one?", KindAware: true}, "ack_asks"},
		{bus.SendInput{Kind: "ack", To: "bob", Content: "got it", KindAware: true}, ""},
		{bus.SendInput{To: "bob", Content: "ordinary update", KindAware: true}, "missing"},
		{bus.SendInput{To: "bob", Content: "ordinary update"}, ""},
		{bus.SendInput{To: "bob", Content: "FYI: ordinary update", KindAware: true}, ""},
	} {
		m := send("alice", tc.input)
		if got := m.Meta["kind_warning"]; got != tc.want {
			t.Errorf("%+v: warning = %q, want %q", tc.input, got, tc.want)
		}
		if strings.Contains(m.Note, "kind: ") != (tc.input.KindAware && tc.want != "") {
			t.Errorf("%+v: note = %q", tc.input, m.Note)
		}
	}
}

func TestTheBusOwnsShadowMetadataAndCanTurnItOff(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "bob", nil)
	ctx := context.Background()
	supplied := map[string]string{
		"kind": "result", "kind_source": "forged", "state": "failing", "route": "now", "kind_warning": "forged", "via": "delegate",
	}
	in := bus.SendInput{To: "bob", Content: "update", KindAware: true, Meta: supplied}
	m, err := b.Send(ctx, "alice", in)
	want := map[string]string{"kind": "", "kind_source": "none", "state": "", "route": "digest", "kind_warning": "missing", "via": "delegate"}
	if err != nil || !maps.Equal(m.Meta, want) || supplied["kind_source"] != "forged" {
		t.Fatalf("metadata = %v, supplied = %v, %v", m.Meta, supplied, err)
	}
	noShadow := func(from string) {
		t.Helper()
		m, err := b.Send(ctx, from, in)
		if err != nil || !maps.Equal(m.Meta, map[string]string{"via": "delegate"}) || strings.Contains(m.Note, "kind: ") {
			t.Fatalf("send from %s: %+v, %v", from, m, err)
		}
	}
	for _, from := range []string{"me", bus.SystemSender, bus.LegacySystemSender} {
		noShadow(from)
	}
	if err := st.SetState(ctx, bus.KindsModeKey, "off"); err != nil {
		t.Fatal(err)
	}
	in.Kind, in.State = "status", "failing"
	noShadow("alice")
	in.Kind = "unknown"
	if _, err := b.Send(ctx, "alice", in); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("off must still validate kind and state: %v", err)
	}
}

func TestShadowKindsLeaveDeliveryAndClaimsAlone(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, priority, content, kind, wantPriority string
		reply, closed                               bool
	}{
		{name: "p1", priority: "p1", content: "update", kind: "fyi", wantPriority: "p1"},
		{name: "p3", priority: "p3", content: "update", kind: "decision", wantPriority: "p3"},
		{name: "unranked", content: "update", kind: "result", wantPriority: "p3"},
		{name: "first reply", priority: "p3", content: "got it", kind: "ack", wantPriority: "p1", reply: true},
		{name: "question reply", priority: "p3", content: bus.ClarifyMarker + " Which one?", kind: "ack", wantPriority: "p1", reply: true},
		{name: "held reply", content: "answer", kind: "result", wantPriority: "p1", reply: true, closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type delivery struct {
				priority, status, held, note, cost, parentStatus string
				defaulted, claimedAtBoundary, claimedAfterDigest bool
			}
			run := func(kind string) delivery {
				b, st := newBus(t)
				for _, name := range []string{"alice", "bob"} {
					addAgent(t, st, name, nil)
				}
				if err := st.SetAgentConfig(ctx, "bob", "unranked_as", "p3"); err != nil {
					t.Fatal(err)
				}
				now := time.Now().Truncate(time.Millisecond)
				b.Now = func() time.Time { return now }
				p := priorityInbox{b, &now}
				p.report(t, now)
				p.claim(t, bus.Boundary)
				in := bus.SendInput{To: "bob/desk", Priority: tc.priority, Kind: kind, KindAware: kind != "", Content: tc.content}
				if tc.reply {
					parent, err := b.Send(ctx, "bob", bus.SendInput{To: "alice", FromSession: "desk", Content: "request"})
					if err != nil {
						t.Fatal(err)
					}
					in.To, in.InReplyTo = "", parent.ID
				}
				if tc.closed {
					if err := b.EndSession(ctx, "bob", "desk"); err != nil {
						t.Fatal(err)
					}
				}
				m, err := b.Send(ctx, "alice", in)
				if err != nil {
					t.Fatal(err)
				}
				stored, err := st.GetMessage(ctx, m.ID)
				if err != nil {
					t.Fatal(err)
				}
				got := delivery{priority: stored.Priority, status: stored.Status, held: m.Held, note: m.Note, cost: m.Cost, defaulted: m.Defaulted}
				if tc.reply {
					parent, err := st.GetMessage(ctx, in.InReplyTo)
					if err != nil {
						t.Fatal(err)
					}
					got.parentStatus = parent.Status
				}
				now = now.Add(bus.Coalesce)
				if tc.closed {
					report(t, b, "bob", "other", "other", bus.TierPush, now)
					msgs, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bob", Session: "other", Push: true, At: bus.Boundary})
					if err != nil || len(msgs) != 0 {
						t.Fatalf("another session claimed held reply: %+v, %v", msgs, err)
					}
					p.report(t, now)
				}
				if got.priority == "p1" {
					p.claim(t, bus.Boundary, m.ID)
					got.claimedAtBoundary = true
				} else {
					p.claim(t, bus.Boundary)
					now = now.Add(bus.DigestEvery)
					p.report(t, now)
					p.claim(t, bus.Turn, m.ID)
					got.claimedAfterDigest = true
				}
				return got
			}
			old, shadow := run(""), run(tc.kind)
			if old.priority != tc.wantPriority || old.status != bus.StatusQueued || old.defaulted != (tc.priority == "") ||
				(old.held == bus.RecipientSessionEnded) != tc.closed || (tc.reply && old.parentStatus != bus.StatusReplied) {
				t.Fatalf("unexpected old-client path: %+v", old)
			}
			note, warning, _ := strings.Cut(shadow.note, "\nkind: ")
			wantWarning := map[string]string{"unranked": "result_not_answer", "question reply": "ack_asks"}[tc.name]
			if code, _, _ := strings.Cut(warning, ";"); code != wantWarning {
				t.Errorf("new-client warning %q, want %q", warning, wantWarning)
			}
			shadow.note = note
			if shadow != old {
				t.Errorf("shadow = %+v, old = %+v", shadow, old)
			}
		})
	}
}
