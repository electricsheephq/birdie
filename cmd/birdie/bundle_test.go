package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestTheBundleCommandTagsAChatOfARunningDaemon(t *testing.T) {
	m := newMachine(t)
	for _, name := range []string{"alice", "bob"} {
		m.run(nil, "agent", "add", name)
	}
	m.serve("")
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	m.client("bob", "b2")
	if _, err := bob.ReportSession(context.Background(), "b1", bus.SessionInput{Name: "b1-desk", Tier: bus.TierPush}); err != nil {
		t.Fatal(err)
	}
	m.run(nil, "role", "set", "lead", "bob/b1")
	m.run(nil, "role", "set", "docs", "bob/b1")
	wantText(t, m.run(nil, "bundle"), "Off: every chat gets its letters as they come")
	out := m.run(nil, "bundle", "lead=10m", "bob/b1=5m", "bob#b2=3m", "docs=1m")
	wantText(t, out, "- 10m: @lead (bob/b1-desk#b1)\n", "- 5m: bob/b1-desk#b1\n",
		"- 3m: bob/b2-desk#b2. Without effect now: birdie doesn't push letters into it\n", "- 1m: @docs (bob/b1-desk#b1)\n")
	for _, other := range []string{m.run(nil, "directory"), m.run(nil, "role"), m.run(nil, "session", "list"), m.run(nil, "status")} {
		if strings.Contains(other, "10m") || strings.Contains(other, "together") || strings.Contains(other, "bundle") {
			t.Errorf("another list shows the tag:\n%s", other)
		}
	}
	m.run(nil, "role", "rm", "docs")
	wantText(t, m.run(nil, "bundle"), "- 1m: @docs (nobody). Without effect now: no chat holds this role\n")
	if out, err := m.try(nil, "bundle", "lad=10m"); err == nil {
		t.Errorf("an unknown role was accepted: %s", out)
	} else {
		wantText(t, out, "there is no role @lad", "usage: birdie bundle")
	}
	wantText(t, m.run(nil, "bundle"), "- 10m: @lead") // a refused list leaves the one there was

	sent, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: "answer", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() []bus.Message {
		t.Helper()
		got, err := bob.PushInboxAt(t.Context(), 4*time.Second, bus.Boundary)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := claim(); len(got) != 0 {
		t.Fatalf("a letter that was to wait: %+v", got)
	}
	if out := m.run(nil, "bundle", "off"); !strings.HasPrefix(out, "Off: ") {
		t.Errorf("off says %s", out)
	}
	if got := claim(); len(got) != 1 || got[0].ID != sent.ID {
		t.Fatalf("after the end of the tag: %+v", got)
	}

	if err := bob.EndSession(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	m.run(nil, "bundle", "lead=10m")
	wantText(t, m.run(nil, "bundle"), "@lead (bob/b1-desk#b1). Without effect now: it isn't running\n")
}
