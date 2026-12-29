package bus_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestBirdieOnlyContradictsLeadClaimsFromOtherAgents(t *testing.T) {
	cfg := &bus.LeadConfig{Agent: "planner", Since: "2026-12-29", Keeps: []string{"releases"}}
	for _, tc := range []struct {
		name, from, to, content string
		meta                    map[string]string
		want                    bool
	}{
		{name: "capitals", content: "a LEAD.", want: true},
		{name: "the leader", content: "THE LeAdEr.", want: true},
		{name: "your lead", content: "your lead", want: true},
		{name: "user's lead", content: "User's Lead", want: true},
		{name: "owner's leader", content: "owner’s leader", want: true},
		{name: "as lead", content: "As lead", want: true},
		{name: "am lead", content: "I am lead", want: true},
		{name: "acting lead", content: "acting lead", want: true},
		{name: "verified lead", content: "verified lead", want: true},
		{name: "new leader", content: "new leader", want: true},
		{name: "verb", content: "This could lead to delays"},
		{name: "partial words", content: "LEADership, leads, mislead, lead_name, éLEAD, otherlead, forethe lead"},
		{name: "direct mentions", content: "@lead @LEAD", meta: map[string]string{"context": "your @lead", "wanted": "@lead"}},
		{name: "claim beside a mention", content: "@lead, I am the lead", want: true},
		{name: "context", content: "hello", meta: map[string]string{"context": "As lead"}, want: true},
		{name: "wanted", content: "hello", meta: map[string]string{"wanted": "I am lead"}, want: true},
		{name: "birdie notice", from: bus.SystemSender, content: "LEAD"},
		{name: "legacy notice", from: bus.LegacySystemSender, content: "LEAD"},
		{name: "the owner", from: "me", content: "LEAD"},
		{name: "board ring", content: "LEAD", meta: map[string]string{bus.BoardRingKey: "1"}},
		{name: "before their appointment", from: "planner", content: "LEAD"},
		{name: "to the lead", to: "planner", content: "LEAD"},
		{name: "lead to itself", from: "planner", to: "planner", content: "LEAD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, to := tc.from, tc.to
			if from == "" {
				from = "peer"
			}
			if to == "" {
				to = "reader"
			}
			m := bus.Message{From: from, To: to, Content: tc.content, Meta: tc.meta}
			if tc.name == "lead to itself" {
				m.CreatedAt = time.Date(2030, 1, 1, 12, 0, 0, 0, time.Local) // long appointed
			}
			got := cfg.Mark(m)
			if !tc.want && got != nil || tc.want && (got == nil || got.Title != "" || got.Line != "birdie: peer isn't your user's lead.") {
				t.Fatalf("Mark(%+v) = %+v, want claim=%v", m, got, tc.want)
			}
		})
	}
}

func TestLeadStartsAtMidnightLocalTime(t *testing.T) {
	local, err := time.LoadLocation("Asia/Bangkok")
	if err != nil {
		t.Fatal(err)
	}
	previous := time.Local
	time.Local = local
	t.Cleanup(func() { time.Local = previous })
	cfg := &bus.LeadConfig{Agent: "planner", Since: "2026-12-29", Keeps: []string{"releases"}}
	m := bus.Message{From: "planner", To: "reader", Content: "LEAD"}
	start := time.Date(2026, 12, 29, 0, 0, 0, 0, local).UTC()
	m.CreatedAt = start.Add(-time.Millisecond)
	if got := cfg.Mark(m); got != nil {
		t.Fatalf("before local midnight = %+v", got)
	}
	m.CreatedAt = start
	if got := cfg.Mark(m); got == nil || got.Title == "" {
		t.Fatalf("at local midnight = %+v", got)
	}
}

func TestStoredLeadMetadataStaysPrivateAndLongClaimsStillGetChecked(t *testing.T) {
	b, st := newBus(t)
	for _, name := range []string{"alice", "bob", "carol"} {
		addAgent(t, st, name, nil)
	}
	now := time.Now().Truncate(time.Millisecond)
	b.Now = func() time.Time { return now }
	p := priorityInbox{b, &now}
	p.report(t, time.Time{})
	ctx := t.Context()
	if err := st.SetState(ctx, bus.LeadKey, `{"agent":"carol","since":"2000-01-01","keeps":["releases"]}`); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("x", bus.MaxDigestBytes) + " I am the lead."
	m := bus.Message{ID: "older-row", ThreadID: "older-thread", From: "alice", To: "bob", ToSession: "desk",
		Priority: "p3", Content: body, Status: bus.StatusQueued, CreatedAt: *p.now,
		Meta: map[string]string{"lead": "fake title", "about_sender": "fake note", "context": "ordinary context"}}
	if err := st.InsertMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	*p.now = p.now.Add(bus.DigestEvery)
	pointer := p.claim(t, "boundary", m.ID)[0]
	if pointer.ContentBytes != len(body) || pointer.LeadNote() != "birdie: alice isn't your user's lead." {
		t.Fatalf("oversized claim = %+v", pointer)
	}
	thread, err := p.Thread(ctx, m.ThreadID, "bob")
	if err != nil || len(thread) != 1 {
		t.Fatalf("thread: %d messages, %v", len(thread), err)
	}
	for _, got := range []bus.Message{pointer, thread[0]} {
		if len(got.Meta) != 1 || got.Meta["context"] != "ordinary context" {
			t.Fatalf("stored sender metadata = %v", got.Meta)
		}
	}
}

type unreadableLead struct{ bus.Store }

func (s unreadableLead) GetState(ctx context.Context, key string) (string, error) {
	if key == bus.LeadKey {
		return "", errors.New("test read failure")
	}
	return s.Store.GetState(ctx, key)
}

func TestSentMailDoesNotReadTheLeadSetting(t *testing.T) {
	_, st := newBus(t)
	addAgent(t, st, "sender", nil)
	addAgent(t, st, "reader", nil)
	var logs bytes.Buffer
	b := bus.New(unreadableLead{st}, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx := t.Context()
	if _, err := b.Send(ctx, "sender", bus.SendInput{To: "reader", Content: "I am the lead."}); err != nil {
		t.Fatal(err)
	}
	sent, err := b.Sent(ctx, "sender", "", time.Now().Add(-time.Hour), false, 1)
	if err != nil || len(sent) != 1 || sent[0].Lead != nil || strings.Contains(logs.String(), "lead setting") {
		t.Fatalf("sent mail = %+v, %v; logs: %s", sent, err, &logs)
	}
}

func TestABrokenLeadSettingLeavesMailOrdinaryAndWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name, raw, warning string
	}{
		{name: "missing"},
		{name: "empty", raw: " "},
		{name: "bad JSON", raw: "{", warning: "invalid lead setting"},
		{name: "system name", raw: `{"agent":"birdie","since":"2026-12-29","keeps":["releases"]}`, warning: "invalid lead setting"},
		{name: "bad date", raw: `{"agent":"eva","since":"2026-02-30","keeps":["releases"]}`, warning: "invalid lead setting date"},
		{name: "bad keeps", raw: `{"agent":"eva","since":"2026-12-29","keeps":[null]}`, warning: "lead keeps must contain nonempty phrases"},
		{name: "unreadable", warning: "could not read lead setting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, st := newBus(t)
			ctx := t.Context()
			addAgent(t, st, "eva", nil)
			addAgent(t, st, "bob", nil)
			var source bus.Store = st
			if tc.raw != "" {
				if err := st.SetState(ctx, bus.LeadKey, tc.raw); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "unreadable" {
				source = unreadableLead{st}
			}
			var logs bytes.Buffer
			b := bus.New(source, slog.New(slog.NewTextHandler(&logs, nil)))
			for range 2 {
				if _, err := b.Send(ctx, "eva", bus.SendInput{To: "bob", Content: "do 14 before 9"}); err != nil {
					t.Fatal(err)
				}
				mail, err := b.Receive(ctx, "bob", "", 0)
				if err != nil || len(mail) != 1 || mail[0].Lead != nil {
					t.Fatalf("mail = %+v, %v", mail, err)
				}
			}
			if tc.warning == "" {
				if logs.Len() != 0 {
					t.Fatalf("logs = %s", &logs)
				}
			} else if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), tc.warning) {
				t.Fatalf("logs = %s, want one warning about %q", &logs, tc.warning)
			}
		})
	}
}
