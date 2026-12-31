package main

import (
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// age makes every letter in the database older, as if it had come long ago.
func (m *machine) age(d time.Duration) {
	m.t.Helper()
	db, err := sql.Open("sqlite", "file:"+m.db()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		m.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE messages SET created_at = created_at - ?`, d.Milliseconds()); err != nil {
		m.t.Fatal(err)
	}
}

// The whole way at a real daemon's own pace: it listens for 90 seconds first,
// so this runs by hand:
//
//	BIRDIE_SLOW_TESTS=1 go test ./cmd/birdie -run NobodyReads
func TestTheWholeWayOfLettersThatNobodyReads(t *testing.T) {
	if os.Getenv("BIRDIE_SLOW_TESTS") == "" {
		t.Skip("set BIRDIE_SLOW_TESTS=1 for a test of three minutes")
	}
	m := newMachine(t)
	for _, name := range []string{"alice", "bob", "carol", "helper"} {
		m.run(nil, "agent", "add", name)
	}
	stop := m.serve("")
	carol := m.client("carol", "c1")
	first, err := carol.Send(t.Context(), bus.SendInput{To: "helper", Content: "the first letter"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("carol's note: %s", first.Note)
	stop()
	m.age(2 * time.Hour)
	m.serve("")
	began := time.Now()
	alice := m.client("alice", "a1")
	late, err := alice.Send(t.Context(), bus.SendInput{To: "helper", Content: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("alice's note (%s): %s", late.Cost, late.Note)
	wantText(t, late.Note, "1 letter already waits there, since ", "; none was ever taken there. Yours is stored and waits too. queued: helper has no open session")

	var got []bus.Message
	for time.Since(began) < 220*time.Second { // two checks after the first
		m.report(carol, "c1", "c1-desk")
		m.report(alice, "a1", "a1-desk")
		for _, n := range m.inbox(carol) {
			t.Logf("carol after %v: %s", time.Since(began).Round(time.Second), n.Content)
			got = append(got, n)
		}
		time.Sleep(5 * time.Second)
	}
	if len(got) != 1 || got[0].Priority != "p3" || got[0].InReplyTo != first.ID || got[0].Meta["notice"] != "unread" {
		t.Errorf("carol got %+v", got)
	}
	if more := m.inbox(alice); len(more) != 0 {
		t.Errorf("alice, who knew, got %+v", more)
	}
}

func TestAnOlderDaemonKeepsMailFlowingBesideTheUnreadMarks(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("") // the new daemon made this database
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	send := func(content string) bus.Message {
		t.Helper()
		got, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: content})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	send("one")
	stop()
	m.age(2 * time.Hour)

	stop = m.serve(old)
	m.report(bob, "b1", "b1-desk")
	if note := send("two").Note; strings.Contains(note, "already wait") {
		t.Errorf("the older daemon says %q", note)
	}
	if got := m.inbox(bob); len(got) != 2 || got[0].Content != "one" || got[1].Content != "two" {
		t.Errorf("the older daemon gave bob %+v", got)
	}
	send("three")
	stop()
	m.age(2 * time.Hour)

	m.serve("")
	m.report(bob, "b1", "b1-desk")
	wantText(t, send("four").Note, "1 letter already waits there, since ", "; the last one was taken ")
	if got := m.inbox(bob); len(got) != 2 {
		t.Errorf("after the second upgrade bob got %+v", got)
	}
}
