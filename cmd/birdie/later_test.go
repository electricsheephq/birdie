package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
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

// claudeDesk is a Claude Code session with a real birdie mcp, whose pushes a
// test reads from its inbox socket.
type claudeDesk struct {
	*oldBridge
	frames chan string
}

// claude starts one. The bridge finds the session in the registry entry of the
// process that started it, so there can be one at a time.
func (m *machine) claude(bin, session string) *claudeDesk {
	m.t.Helper()
	dir, err := os.MkdirTemp("", "bd") // a socket's path must be short
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { os.Remove(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { l.Close() })
	d := &claudeDesk{frames: make(chan string, 32)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var frame struct{ Message struct{ Content string } }
			if json.NewDecoder(c).Decode(&frame) == nil {
				d.frames <- frame.Message.Content
			}
			c.Close()
		}
	}()
	entry, _ := json.Marshal(map[string]any{"sessionId": session, "cwd": "/work/desk", "status": "idle", "statusUpdatedAt": time.Now().UnixMilli(), "messagingSocketPath": l.Addr().String()})
	registry := filepath.Join(m.home, ".claude", "sessions")
	if err := os.MkdirAll(registry, 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registry, fmt.Sprintf("%d.json", os.Getpid())), entry, 0o600); err != nil {
		m.t.Fatal(err)
	}
	d.oldBridge = m.bridge(bin, "claude", "CLAUDECODE=1")
	return d
}

// quit closes the bridge, as Claude Code does, and waits until it is gone.
func (d *claudeDesk) quit() {
	d.in.(io.Closer).Close()
	io.Copy(io.Discard, d.out)
}

// frame is the next push.
func (d *claudeDesk) frame() string {
	d.t.Helper()
	select {
	case f := <-d.frames:
		return f
	case <-time.After(20 * time.Second):
		d.t.Fatal("nothing was pushed")
		return ""
	}
}

func TestTheToolAndItsOfferAreOnlyThereForAChosenSession(t *testing.T) {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "claude")
	m.serve("")
	alice := m.client("alice", "a1")
	const listed, offer = `"name":"later"`, "\nNot what you're on? later(message_id)"
	letter := func(d *claudeDesk, session string) (string, string) {
		t.Helper()
		sent, err := alice.Send(t.Context(), bus.SendInput{To: "claude/" + session, Priority: "p1", Content: "Please look"})
		if err != nil {
			t.Fatal(err)
		}
		return sent.ID, d.frame()
	}

	before := m.claude("", "c1")
	if got := before.call("tools/list", map[string]any{}); strings.Contains(got, listed) {
		t.Error("listed with the setting off")
	}
	if _, text := letter(before, "c1"); strings.Contains(text, "later(") {
		t.Errorf("offered with the setting off:\n%s", text)
	}
	m.run(nil, "role", "set", "lead", "claude/c1")
	wantText(t, m.run(nil, "later", "lead"), "once they have started or reconnected birdie")
	// The tool isn't in this client's list yet, so letters don't name it.
	if _, text := letter(before, "c1"); strings.Contains(text, "later(") {
		t.Errorf("offered without the tool:\n%s", text)
	}

	before.quit()

	again := m.claude("", "c1")
	if got := again.call("tools/list", map[string]any{}); !strings.Contains(got, listed) {
		t.Error("not listed for the session that may use it")
	}
	id, text := letter(again, "c1")
	if !strings.Contains(text, offer) { // the poll that took it began before the list was read
		id, text = letter(again, "c1")
	}
	if !strings.HasSuffix(text, offer) || strings.Contains(text, "other tools such as SendMessage") {
		t.Errorf("the letter:\n%s", text)
	}
	wantText(t, again.tool("later", map[string]any{}), "message_id is required")
	wantText(t, again.tool("later", map[string]any{"message_id": id, "minutes": 3}), "minutes must be from 5 to 120", `"isError":true`)
	wantText(t, again.tool("later", map[string]any{"message_id": id, "minutes": 5}), "It sleeps until ", "This is sleep 1 of 2.", `"isError":false`)
	m.hasten(0)
	wantText(t, again.frame(), "Back from sleep 1 of 2", "Answer the letter it names, not the reminder.")
	wantText(t, again.tool("later", map[string]any{"message_id": id, "until": "next pause"}), "It comes back with your next digest. This is sleep 2 of 2.")

	again.quit()

	other := m.claude("", "c2")
	if got := other.call("tools/list", map[string]any{}); strings.Contains(got, listed) {
		t.Error("listed for a session without the role")
	}
	id, text = letter(other, "c2")
	if strings.Contains(text, "later(") || !strings.Contains(text, "other tools such as SendMessage") {
		t.Errorf("another session's letter:\n%s", text)
	}
	wantText(t, other.tool("later", map[string]any{"message_id": id}), "later isn't switched on for this session")
}

func TestLaterShowsAndChangesTheSetting(t *testing.T) {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "helper", "--acp", "true")
	m.serve("")
	m.client("alice", "a1")
	m.run(nil, "role", "set", "lead", "alice/a1")
	m.run(nil, "role", "set", "build", "helper")
	wantText(t, m.run(nil, "later"), "Off: no session can put a letter to sleep")
	for _, role := range []string{"nobody", "build"} {
		if out, err := m.try(nil, "later", "lead", role); err == nil || !strings.Contains(out, "no session holds a role @"+role) {
			t.Errorf("%s: %v\n%s", role, err, out)
		}
	}
	wantText(t, m.run(nil, "later"), "Off: ")
	wantText(t, m.run(nil, "later", "@lead"), "- @lead (alice/a1-desk#a1)")
	m.run(nil, "role", "rm", "lead")
	wantText(t, m.run(nil, "later"), "- @lead (no session holds this role now)")
	wantText(t, m.run(nil, "later", "off"), "Off: ")
	wantText(t, m.run(nil, "later"), "Off: ")
}

func TestALetterSleepsThroughAnOlderDaemon(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve(old) // the older daemon made this database
	alice, bob := m.client("alice", "a1"), m.client("bob", "proc-1")
	var ids []string
	for _, text := range []string{"first", "second", "third"} {
		sent, err := alice.Send(t.Context(), bus.SendInput{To: "bob/proc-1", Content: text})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sent.ID)
	}
	m.inbox(bob)
	stop()

	stop = m.serve("")
	m.report(bob, "proc-1", "desk")
	m.run(nil, "role", "set", "lead", "bob/proc-1")
	m.run(nil, "later", "lead")
	for _, id := range ids {
		if _, err := bob.Sleep(t.Context(), id, bus.LaterInput{}); err != nil {
			t.Fatal(err)
		}
	}
	stop()

	stop = m.serve(old)
	m.hasten(0)
	// Meanwhile the session gets its real id, and answers one letter.
	if _, err := bob.ReportSession(t.Context(), "real", bus.SessionInput{Name: "desk", Replaces: "proc-1"}); err != nil {
		t.Fatal(err)
	}
	bob.SetSession("real")
	if _, err := bob.Send(t.Context(), bus.SendInput{InReplyTo: ids[0], Content: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.Sleep(t.Context(), ids[1], bus.LaterInput{}); err == nil {
		t.Error("the older daemon knows later")
	}
	if got := m.inbox(bob); len(got) != 0 {
		t.Errorf("the older daemon woke %+v", got)
	}
	if got := m.inbox(alice); len(got) != 1 || got[0].Content != "done" {
		t.Errorf("mail doesn't flow in the older daemon: %+v", got)
	}
	stop()

	for range 2 { // and again, to see that it stays with one each
		stop = m.serve("")
		m.report(bob, "real", "desk")
		var got []bus.Message
		for began := time.Now(); len(got) < len(ids)-1 && time.Since(began) < 10*time.Second; time.Sleep(100 * time.Millisecond) {
			got = append(got, m.inbox(bob)...)
		}
		if len(ids) == 1 {
			if len(got) != 0 {
				t.Errorf("came back twice: %+v", got)
			}
		} else if len(got) != 2 || !strings.Contains(got[0].Content+got[1].Content, `"second"`) || !strings.Contains(got[0].Content+got[1].Content, `"third"`) {
			t.Errorf("after the second upgrade bob got %+v", got)
		}
		ids = ids[:1]
		stop()
		stop = m.serve(old)
		m.report(bob, "real", "desk")
		if got := m.inbox(bob); len(got) != 0 {
			t.Errorf("the older daemon has more: %+v", got)
		}
		stop()
	}
}

// At the daemon's own pace: it listens for 90 seconds before it takes a session
// as closed, so this runs by hand:
//
//	BIRDIE_SLOW_TESTS=1 go test ./cmd/birdie -run ReaderCloses
func TestTheWholeWayOfALetterWhoseReaderCloses(t *testing.T) {
	if os.Getenv("BIRDIE_SLOW_TESTS") == "" {
		t.Skip("set BIRDIE_SLOW_TESTS=1 for a test of two minutes")
	}
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("")
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	m.run(nil, "role", "set", "lead", "bob/b1")
	m.run(nil, "later", "lead")
	sent, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: "Please look"})
	if err != nil {
		t.Fatal(err)
	}
	m.inbox(bob)
	if _, err := bob.Sleep(t.Context(), sent.ID, bus.LaterInput{}); err != nil {
		t.Fatal(err)
	}
	if err := bob.EndSession(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	stop()
	m.hasten(0)
	m.serve("")
	began := time.Now()
	var got []bus.Message
	for time.Since(began) < 230*time.Second { // two checks after the first
		m.report(alice, "a1", "a1-desk")
		if msgs := m.inbox(alice); len(msgs) > 0 {
			t.Logf("after %v: %s", time.Since(began).Round(time.Second), msgs[0].Content)
			got = append(got, msgs...)
		}
		time.Sleep(5 * time.Second)
	}
	if len(got) != 1 || got[0].Priority != "p3" {
		t.Fatalf("alice got %+v", got)
	}
	m.report(bob, "b1", "b1-desk")
	if got := m.inbox(bob); len(got) != 1 || got[0].InReplyTo != sent.ID {
		t.Fatalf("back again, bob got %+v", got)
	}
}

func TestAnOlderDaemonsAnswerStopsAReminderThatAlreadyWaits(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("")
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	m.run(nil, "role", "set", "lead", "bob/b1")
	m.run(nil, "later", "lead")
	var ids []string
	for _, text := range []string{"first", "second"} {
		sent, err := alice.Send(t.Context(), bus.SendInput{To: "bob/b1", Content: text})
		if err != nil {
			t.Fatal(err)
		}
		m.inbox(bob)
		ids = append(ids, sent.ID)
	}
	for _, id := range ids {
		if _, err := bob.Sleep(t.Context(), id, bus.LaterInput{Until: bus.NextPause}); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	stop = m.serve(old) // bob doesn't read there: the older daemon would hand both over
	if _, err := bob.Send(t.Context(), bus.SendInput{InReplyTo: ids[0], Content: "done"}); err != nil {
		t.Fatal(err)
	}
	stop()
	m.serve("")
	m.report(bob, "b1", "b1-desk")
	if got := m.inbox(bob); len(got) != 1 || got[0].InReplyTo != ids[1] {
		t.Errorf("bob got %+v", got)
	}
}
