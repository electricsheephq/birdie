package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// hasten makes every letter that sleeps due in a few seconds.
func (m *machine) hasten(in time.Duration) {
	m.t.Helper()
	db, err := sql.Open("sqlite", "file:"+m.db()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		m.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE sleeps SET wake_at = ? WHERE woke_at = 0`, time.Now().Add(in).UnixMilli()); err != nil {
		m.t.Fatal(err)
	}
}

func TestALetterSleepsTwiceAndComesBackEachTimeOnARealDaemon(t *testing.T) {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("")
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	sent, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: "Please look at the guide\nand more", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.inbox(bob); len(got) != 1 {
		t.Fatalf("bob got %+v", got)
	}
	if _, err := bob.Sleep(t.Context(), sent.ID, bus.LaterInput{}); err == nil || !strings.Contains(err.Error(), "later isn't switched on for this session") {
		t.Fatalf("with the setting off: %v", err)
	}
	m.run(nil, "role", "set", "lead", "bob/b1")
	wantText(t, m.run(nil, "later", "lead"), "- @lead (bob/b1-desk#b1)")
	receipt := func(state, note string) {
		t.Helper()
		msgs, err := alice.Thread(t.Context(), sent.ThreadID)
		if err != nil || msgs[0].Receipt.State != state || !strings.HasPrefix(msgs[0].Receipt.Note, note) {
			t.Fatalf("receipt %+v, %v; want %s %q", msgs[0].Receipt, err, state, note)
		}
	}
	receipt("delivered", "")
	for sleep, last := range []string{"sleep 1 of 2", "It can't sleep again: answer it"} {
		text, err := bob.Sleep(t.Context(), sent.ID, bus.LaterInput{})
		if err != nil {
			t.Fatal(err)
		}
		t.Log(text)
		receipt("sleeping", "read, sleeping until ")
		m.hasten(3 * time.Second)
		if sleep == 0 {
			stop()
			m.run(nil, "later", "off") // what sleeps comes back all the same
			m.serve("")
		}
		var got []bus.Message
		for began := time.Now(); len(got) == 0 && time.Since(began) < 20*time.Second; time.Sleep(200 * time.Millisecond) {
			got = m.inbox(bob)
		}
		if len(got) != 1 || got[0].From != bus.SystemSender || got[0].Priority != "p1" || got[0].ThreadID != sent.ThreadID {
			t.Fatalf("bob got %+v", got)
		}
		t.Log(got[0].Content)
		wantText(t, got[0].Content, last, `"Please look at the guide"`, "alice/a1-desk#a1", sent.ID)
		receipt("delivered", "")
		m.run(nil, "later", "lead")
	}
	if _, err := bob.Sleep(t.Context(), sent.ID, bus.LaterInput{}); err == nil || !strings.Contains(err.Error(), "slept twice: answer it, hand it to somebody by name, or say no") {
		t.Fatalf("the third time: %v", err)
	}
	if got := m.inbox(alice); len(got) != 0 {
		t.Errorf("the sender was woken: %+v", got)
	}
}
