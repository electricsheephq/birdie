package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
)

func (m *machine) refused(c *client.Client, to, content string) {
	m.t.Helper()
	_, err := c.Send(context.Background(), bus.SendInput{To: to, Content: content})
	var api *client.APIError
	if !errors.As(err, &api) || api.Code != bus.RecipientSessionEnded || api.Status != http.StatusNotFound {
		m.t.Fatalf("a letter to a closed session: %v", err)
	}
	wantText(m.t, err.Error(), "send to a running one", "Birdie keeps who wrote")
}

func TestAClosedSessionReadsWhatWasRefusedOnARealDaemon(t *testing.T) {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("")
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	if err := bob.EndSession(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	m.refused(alice, "bob/b1", "FYI: the build is red\nmore about it")
	stop()
	m.serve("")
	other := m.client("bob", "b2")
	if got := m.inbox(other); len(got) != 0 {
		t.Fatalf("another session got %+v", got)
	}
	m.report(bob, "b1", "b1-desk")
	m.report(bob, "b1", "b1-desk")
	got := m.inbox(bob)
	if len(got) != 1 || got[0].From != bus.SystemSender {
		t.Fatalf("back again, bob got %+v", got)
	}
	wantText(t, got[0].Content, "1 letter to it was refused", `alice/a1-desk#a1, fyi: "FYI: the build is red"`)
	if strings.Contains(got[0].Content, "more about it") {
		t.Errorf("more than the first line: %s", got[0].Content)
	}
}

// The whole way, at the daemon's own pace: it listens for 90 seconds before it
// takes any session as closed, so this runs by hand:
//
//	BIRDIE_SLOW_TESTS=1 go test ./cmd/birdie -run WholeWay
func TestTheWholeWayOfALetterToAClosedSession(t *testing.T) {
	if os.Getenv("BIRDIE_SLOW_TESTS") == "" {
		t.Skip("set BIRDIE_SLOW_TESTS=1 for a test of two minutes")
	}
	m := newMachine(t)
	for _, name := range []string{"alice", "bob", "carol"} {
		m.run(nil, "agent", "add", name)
	}
	m.serve("")
	alice, bob, carol := m.client("alice", "a1"), m.client("bob", "b1"), m.client("carol", "c1")
	m.run(nil, "role", "set", "docs", "bob/b1")
	m.run(nil, "role", "set", "lead", "carol/c1")
	m.run(nil, "closed-notice", "lead=1m")
	closed := time.Now()
	if err := bob.EndSession(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	m.refused(alice, "bob/b1", "Please publish the guide")

	var letters []bus.Message
	for time.Since(closed) < 170*time.Second { // two checks after the first letter
		m.report(carol, "c1", "c1-desk")
		if got := m.inbox(carol); len(got) > 0 {
			t.Logf("%d letters after %v:\n%s", len(got), time.Since(closed).Round(time.Second), got[0].Content)
			letters = append(letters, got...)
		}
		time.Sleep(5 * time.Second)
	}
	if len(letters) != 1 || letters[0].From != bus.SystemSender || letters[0].Priority != "p1" {
		t.Fatalf("the role got %+v", letters)
	}
	wantText(t, letters[0].Content, "@docs: bob/b1-desk#b1, closed since", "Refused: 1 letter.", "alice/a1-desk#a1")

	m.report(bob, "b1", "b1-desk")
	got := m.inbox(bob)
	if len(got) != 1 {
		t.Fatalf("back again, bob got %+v", got)
	}
	t.Logf("back again:\n%s", got[0].Content)
	wantText(t, got[0].Content, `alice/a1-desk#a1: "Please publish the guide"`)
	if msgs := m.inbox(bob); len(msgs) != 0 {
		t.Errorf("told twice: %+v", msgs)
	}
}

func TestClosedNoticeShowsAndChangesTheSetting(t *testing.T) {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "helper", "--acp", "true")
	m.serve("")
	alice := m.client("alice", "a1")
	m.run(nil, "role", "set", "lead", "alice/a1")
	m.run(nil, "role", "set", "build", "helper")
	wantText(t, m.run(nil, "closed-notice"), "Off: birdie tells nobody")
	for _, tc := range [][2]string{{"nobody=15m", "there is no role @nobody"}, {"lead=30s", "from 1m to 24h"}, {"lead", "usage: birdie closed-notice"}, {"build=15m", "held by helper"}} {
		if out, err := m.try(nil, "closed-notice", tc[0]); err == nil || !strings.Contains(out, tc[1]) {
			t.Errorf("%s: %v\n%s", tc[0], err, out)
		}
	}
	wantText(t, m.run(nil, "closed-notice"), "Off: birdie tells nobody")
	one := m.run(nil, "closed-notice", "lead=15m")
	wantText(t, one, "While none of them is running, birdie tells nobody.", "Better choose a second role", "birdie closed-notice lead=15m ROLE=TIME")
	m.run(nil, "role", "set", "second", "alice/a1")
	set := m.run(nil, "closed-notice", "lead=15m", "second=60m")
	wantText(t, set, "birdie tells:\n- after 15m: @lead (alice/a1-desk#a1)\n- after 60m: @second (alice/a1-desk#a1)\n")
	if strings.Contains(set, "Better choose") {
		t.Errorf("asks for a second role that is there:\n%s", set)
	}
	if err := alice.EndSession(t.Context(), "a1"); err != nil {
		t.Fatal(err)
	}
	m.run(nil, "role", "rm", "second")
	gone := m.run(nil, "closed-notice")
	wantText(t, gone, "@lead (alice/a1-desk#a1, not running now, so the next one is told instead)\n", "@second (nobody holds this role now)\n", "None of them is running now, so birdie tells nobody")
	wantText(t, m.run(nil, "closed-notice", "off"), "Off: birdie tells nobody")
	wantText(t, m.run(nil, "closed-notice"), "Off: birdie tells nobody")
}

func TestAnOlderDaemonIgnoresRefusalsAndTheNextOneStillTells(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve(old) // the older daemon made this database
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	stop()
	stop = m.serve("")
	if err := bob.EndSession(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	m.refused(alice, "bob/b1", "first")
	stop()

	stop = m.serve(old)
	if _, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: "second"}); err == nil || strings.Contains(err.Error(), "Birdie keeps") {
		t.Errorf("the older daemon's refusal: %v", err)
	}
	m.report(bob, "b1", "b1-desk")
	if got := m.inbox(bob); len(got) != 0 {
		t.Errorf("the older daemon told %+v", got)
	}
	if _, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: "third"}); err != nil {
		t.Error(err)
	}
	if got := m.inbox(bob); len(got) != 1 || got[0].Content != "third" {
		t.Errorf("mail doesn't flow in the older daemon: %+v", got)
	}
	stop()

	m.serve("")
	m.report(bob, "b1", "b1-desk")
	if got := m.inbox(bob); len(got) != 1 || !strings.Contains(got[0].Content, `"first"`) {
		t.Errorf("after the second upgrade bob got %+v", got)
	}
}
