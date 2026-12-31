package bus_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func (s *shop) write(from, to, priority, content string) bus.Message {
	s.Helper()
	agent, session, _ := strings.Cut(from, "/")
	return s.sendAs(agent, bus.SendInput{To: to, FromSession: session, Priority: priority, Content: content})
}

func (s *shop) sendAs(agent string, in bus.SendInput) bus.Message {
	s.Helper()
	m, err := s.b.Send(s.Context(), agent, in)
	if err != nil {
		s.Fatal(err)
	}
	return m
}

func (s *shop) at(t time.Time) string { return t.Local().Format("Jan 2 15:04") }

// only takes the one notice about unread letters a session has.
func (s *shop) only(session string) bus.Message {
	s.Helper()
	got := s.notices(session)
	if len(got) != 1 || got[0].Meta["notice"] != "unread" {
		s.Fatalf("%s got %d notices: %+v", session, len(got), got)
	}
	return got[0]
}

// says checks that a send heard about letters that already lie there.
func (s *shop) says(m bus.Message, sentence string) {
	s.Helper()
	if !strings.HasPrefix(m.Note, sentence) || len(m.Note) <= len(sentence) || m.Cost != "waits" {
		s.Errorf("the note (%s) is %q, want it to start with %q", m.Cost, m.Note, sentence)
	}
}

func (s *shop) silent(when string, m bus.Message) {
	s.Helper()
	if strings.Contains(m.Note, "already wait") {
		s.Errorf("%s: %q", when, m.Note)
	}
}

// minutes lets time go by, with the sessions named still open, and checks
// every ten minutes.
func (s *shop) minutes(n int, open ...string) {
	s.Helper()
	for ; n > 0; n -= 10 {
		s.pass(time.Duration(min(n, 10))*time.Minute, open...)
	}
}

func TestASenderHearsAtOnceThatNobodyHasReadABoxSinceYesterday(t *testing.T) {
	// carol has no session, as an agent that nobody opened. bob's reports but
	// never fetches.
	for _, box := range []string{"carol", "bob/b1"} {
		s := newShop(t)
		s.open("alice/a1", "dave/d1", "bob/b1")
		agent, session, _ := strings.Cut(box, "/")
		s.write("dave/d1", box, "", "read in time")
		taken := s.now.Add(time.Minute)
		s.now = taken
		if got := s.notices(agent + "/" + session); len(got) != 0 || s.waiting() != 0 {
			t.Fatalf("got %+v", got)
		}
		s.now = s.now.Add(2 * time.Hour)
		s.open("bob/b1")
		oldest := s.now
		s.silent(box, s.write("dave/d1", box, "", "first"))
		s.now = s.now.Add(59 * time.Minute)
		s.open("bob/b1")
		s.silent(box+" before the hour", s.write("dave/d1", box, "p0", "second"))
		s.now = s.now.Add(23 * time.Hour)
		s.open("bob/b1")
		m := s.write("alice/a1", box, "p1", "third")
		s.says(m, "2 letters already wait there, the oldest since "+s.at(oldest)+"; the last one was taken "+s.at(taken)+". Yours is stored and waits too. queued")
		if stored, err := s.st.GetMessage(t.Context(), m.ID); err != nil || stored.Status != bus.StatusQueued || stored.To != agent || stored.ToSession != session {
			t.Errorf("stored as %+v, %v", stored, err)
		}
	}
}

func (s *shop) waiting() (n int) {
	s.Helper()
	if err := s.query(`SELECT COUNT(*) FROM messages WHERE status IN ('queued', 'claimed')`, &n); err != nil {
		s.Fatal(err)
	}
	return n
}

func TestASenderHearsOnceAfterAnHourThatNobodyTookItsLetter(t *testing.T) {
	for _, box := range []string{"carol", "bob/b1"} {
		s := newShop(t)
		s.open("alice/a1", "alice/a2", "bob/b1")
		sent := s.now
		m := s.write("alice/a1", box, "", "hello")
		s.silent("the first letter", m)
		s.minutes(60, "alice/a1", "alice/a2", "bob/b1")
		s.quietDesk("within the hour", "alice/a1", "alice/a2")
		s.pass(time.Minute, "alice/a1", "bob/b1")
		n := s.only("alice/a1")
		where := "carol (no session named)"
		if box != "carol" {
			where = "bob/desk#b1"
		}
		if want := "Your letter " + m.ID + " to " + where + " is still waiting. It has waited there since " + s.at(sent) +
			"; none was ever taken there. It stays there. No reply or resend needed."; n.Content != want {
			t.Errorf("got  %s\nwant %s", n.Content, want)
		}
		if n.Priority != "p3" || n.ThreadID != m.ThreadID || n.InReplyTo != m.ID || n.Meta["messages"] != m.ID || n.From != bus.SystemSender {
			t.Errorf("notice = %+v", n)
		}
		s.minutes(180, "alice/a1", "alice/a2", "bob/b1")
		s.quietDesk("told already", "alice/a1", "alice/a2", "bob/b2")
		if stored, err := s.st.GetMessage(t.Context(), m.ID); err != nil || stored.Status != bus.StatusQueued {
			t.Errorf("the letter is %+v, %v", stored, err)
		}
	}
}

func TestOneNoticeNamesAllLettersOfASenderAndNotThoseOfAnother(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.open(open...)
	first := s.write("alice/a1", "bob/b1", "p1", "one")
	other := s.write("dave/d1", "bob/b1", "p1", "from dave")
	s.write("alice/a1", "bob/b1", "p3", "can wait")
	s.write("alice", "bob/b1", "p1", "from the command line")
	elsewhere := s.write("alice/a1", "carol", "p1", "another box")
	s.pass(30*time.Minute, open...)
	second := s.write("alice/a1", "bob/b1", "", "two") // comes due half an hour later
	s.pass(31*time.Minute, open...)
	got := s.notices("alice/a1")
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Meta["messages"] != first.ID+","+second.ID || got[0].ThreadID != first.ThreadID || got[1].Meta["messages"] != elsewhere.ID {
		t.Errorf("got %+v", got)
	}
	s.contains(got[0].Content, "Your 2 letters "+first.ID+", "+second.ID+" to bob/desk#b1 are still waiting.", "The oldest has waited there since", "They stay there. ")
	if n := s.only("dave/d1"); n.Meta["messages"] != other.ID {
		t.Errorf("dave got %+v", n)
	}
	s.minutes(120, open...)
	s.quietDesk("told already", "alice/a1", "dave/d1", "alice/")
}

func TestASenderThatHeardAtTheSendGetsNoNotice(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.open(open...)
	s.write("dave/d1", "bob/b1", "p1", "one")
	s.pass(30*time.Minute, open...)
	s.write("alice/a1", "bob/b1", "p1", "before it was late")
	s.pass(31*time.Minute, open...)
	s.only("dave/d1")
	s.says(s.write("alice/a1", "bob/b1", "p1", "two"), "2 letters already wait there")
	s.minutes(180, open...)
	s.quietDesk("heard at the send", "alice/a1")
}

func TestLettersThatCanWaitCauseNothingButHearIt(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.open(open...)
	s.write("dave/d1", "bob/b1", "p3", "an update")
	if err := s.st.InsertMessage(t.Context(), bus.Message{ID: "n", ThreadID: "n", From: bus.SystemSender, To: "bob", ToSession: "b1", Priority: "p1",
		Content: "a notice from birdie", Status: bus.StatusQueued, CreatedAt: s.now}); err != nil {
		t.Fatal(err)
	}
	s.minutes(120, open...)
	s.quietDesk("a p3", "dave/d1")
	s.silent("behind a p3", s.write("alice/a1", "bob/b1", "p1", "one"))
	since := s.now
	s.minutes(70, open...)
	s.only("alice/a1")
	s.says(s.write("dave/d1", "bob/b1", "p3", "another update"), "1 letter already waits there, since "+s.at(since)+"; none was ever taken there. Yours is stored and waits too. ")
}

func TestALetterTakenBeforeTheCheckNeedsNoNotice(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "bob/b1"}
	s.open(open...)
	s.write("alice/a1", "bob/b1", "p1", "one")
	s.now = s.now.Add(61 * time.Minute)
	s.open(open...)
	taken := take(t, s.b, "bob", "b1")
	if len(taken) != 1 {
		t.Fatalf("took %+v", taken)
	}
	left := s.write("alice/a1", "bob/b1", "p1", "two")
	s.silent("while the first is being shown", left)
	s.pass(0)
	s.quietDesk("taken in time", "alice/a1")
	if err := s.b.Ack(t.Context(), "bob", taken[0].ID, taken[0].LeaseUntil); err != nil {
		t.Fatal(err)
	}
	when := s.now
	s.minutes(61, open...)
	n := s.only("alice/a1")
	s.contains(n.Content, "Your letter "+left.ID+" to", "; the last one was taken "+s.at(when)+". It stays")
}

// A session in a long turn takes one letter and leaves the next ones.
func TestLettersBehindALongTurnSayThatOneIsBeingShown(t *testing.T) {
	s := newShop(t)
	at := func() {
		report(t, s.b, "bob", "b1", "desk", bus.TierPush, s.now)
		s.open("alice/a1", "dave/d1")
	}
	at()
	s.write("dave/d1", "bob/b1", "p1", "starts the turn")
	s.now = s.now.Add(time.Minute)
	got, err := s.b.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: "b1", Push: true, At: bus.Turn, Lease: 3 * time.Hour})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	m := s.write("dave/d1", "bob/b1", "p1", "waits for the end of it")
	for range 7 {
		s.now = s.now.Add(10 * time.Minute)
		at()
		s.pass(0)
	}
	if n := s.only("dave/d1"); n.Meta["messages"] != m.ID || !strings.Contains(n.Content, "; one is being shown there right now. It stays") {
		t.Errorf("notice = %+v", n)
	}
	s.says(s.write("alice/a1", "bob/b1", "p1", "me too"), "1 letter already waits there, since "+s.at(m.CreatedAt)+"; one is being shown there right now. Yours is stored and waits too. Usually: ")
}

func TestAFocusHoldStartsTheHourAnew(t *testing.T) {
	// The second box is the one of no session, which bob's default reads.
	for _, box := range []string{"bob/b1", "bob"} {
		s := newShop(t)
		open := []string{"alice/a1", "dave/d1", "bob/b1"}
		s.open(open...)
		s.write("alice/a1", box, "p1", "one")
		end := s.now.Add(3 * time.Hour)
		if _, err := s.b.SetHold(t.Context(), "bob", "b1", end); err != nil {
			t.Fatal(err)
		}
		s.minutes(170, open...)
		s.silent("in the hold", s.write("dave/d1", box, "p1", "two"))
		s.silent("p0 in the hold", s.write("dave/d1", box, "p0", "three"))
		s.minutes(70, open...) // an hour after the end of the hold, less than one of it
		s.quietDesk("the hold and the hour after it", "alice/a1", "dave/d1")
		s.silent("within the hour after it", s.write("dave/d1", box, "p1", "four"))
		s.pass(time.Minute, open...)
		s.only("alice/a1")
		s.only("dave/d1")
		s.says(s.write("dave/d1", box, "p1", "five"), "4 letters already wait there")
	}
}

func TestAStoppedSessionKeepsItsOwnNote(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1"}
	s.open(append(open, "bob/b1")...)
	asked := s.write("bob/b1", "alice/a1", "p1", "a question")
	s.write("dave/d1", "bob/b1", "p1", "one")
	s.end("bob/b1") // which tells dave that his letter is held
	if got := s.notices("dave/d1"); len(got) != 1 || got[0].Meta["notice"] != "held" {
		t.Fatalf("dave got %+v", got)
	}
	s.minutes(120, open...)
	m := s.sendAs("alice", bus.SendInput{InReplyTo: asked.ID, FromSession: "a1", Content: "an answer"})
	if m.Held == "" || !strings.HasPrefix(m.Note, "queued: bob · desk has no birdie right now") {
		t.Errorf("the note is %q", m.Note)
	}
	s.notices("alice/a1") // bob's question
	s.minutes(120, open...)
	s.quietDesk("held letters have their own notice", "alice/a1", "dave/d1")
	s.minutes(70, append(open, "bob/b1")...)
	s.quietDesk("and nothing more when it is back", "alice/a1", "dave/d1")
}

func TestASilentSessionIsLeftToTheHeldNotice(t *testing.T) {
	s := newShop(t)
	s.open("alice/a1", "bob/b1")
	s.write("alice/a1", "bob/b1", "p1", "one")
	s.minutes(70, "alice/a1") // bob's session no longer reports
	s.quietDesk("a silent session", "alice/a1")
}

func TestASenderLearnsWhoReads(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "bob/b0", "bob/b1", "bob/b2", "bob/b3", "bob/b4", "bob/b5", "bob/b6", "carol/c1"}
	s.open(open...)
	stuck := s.write("alice/a1", "bob/b0", "p1", "one")
	s.write("bob/b0", "bob/b6", "p1", "long ago")
	s.notices("bob/b6")
	s.now = s.now.Add(61 * time.Minute)
	s.open(open...)
	if m := s.write("carol/c1", "bob/b0", "p3", "new"); strings.Contains(m.Note, "Running sessions") {
		t.Errorf("nobody took a letter within the hour: %q", m.Note)
	}
	for _, id := range []string{"b2", "b1", "b5", "b4", "b3"} { // b3 last
		s.now = s.now.Add(time.Second)
		s.write("alice/a1", "bob/"+id, "p1", "hi")
		s.notices("bob/" + id)
	}
	s.write("alice/a1", "carol/c1", "p1", "another agent")
	s.notices("carol/c1")
	s.end("bob/b4")
	const three = "Yours is stored and waits too. Running sessions that took a letter within the last hour: bob/desk#b3, bob/desk#b5, bob/desk#b1. They are other conversations: don't send this again unless one of them should do it instead. queued"
	m := s.write("carol/c1", "bob/b0", "p3", "new")
	s.says(m, "1 letter already waits there")
	s.contains(m.Note, three)
	// Another session is no way around for what belongs to a thread.
	for _, in := range []bus.SendInput{{InReplyTo: m.ID}, {ThreadID: stuck.ThreadID, To: "bob/b0"}} {
		in.Content, in.FromSession = "more", "c1"
		agent := "carol"
		if in.ThreadID != "" {
			agent, in.FromSession = "alice", "a1"
		}
		m := s.sendAs(agent, in)
		s.says(m, "")
		s.contains(m.Note, "Yours is stored and waits too. queued")
	}
	// Nor is the sender itself one of them.
	m = s.write("bob/b3", "bob/b0", "p1", "to my neighbour")
	s.contains(m.Note, "within the last hour: bob/desk#b5, bob/desk#b1, bob/desk#b2.")
	// Nor one that holds its inbox.
	if _, err := s.b.SetHold(t.Context(), "bob", "b5", s.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.contains(s.write("carol/c1", "bob/b0", "p3", "new").Note, "within the last hour: bob/desk#b3, bob/desk#b1, bob/desk#b2.")
	// And a deadline can't hold there.
	m = s.sendAs("carol", bus.SendInput{To: "bob/b0", FromSession: "c1", Priority: "p1", Content: "I merge at the time unless you say HOLD", ProceedAt: s.now.Add(2 * time.Hour).Format(time.RFC3339)})
	s.contains(m.Note, " instead. It may be read only after your deadline: move the deadline. queued")
}

// The session that would take the letters for no session is no way around them,
// also when it takes others.
func TestTheReaderOfABoxIsNotNamedAsAnother(t *testing.T) {
	s := newShop(t)
	s.open("alice/a1", "bob/b1", "bob/b2")
	s.write("alice/a1", "bob", "p1", "lies there")
	s.now = s.now.Add(61 * time.Minute)
	s.open("alice/a1", "bob/b2")
	s.now = s.now.Add(time.Second)
	s.open("bob/b1") // the latest is the default
	for _, id := range []string{"b2", "b1"} {
		m := s.write("alice/a1", "bob/"+id, "p1", "hi")
		got, err := s.b.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "bob", Session: id, Thread: m.ThreadID})
		if err != nil || len(got) != 1 || got[0].ID != m.ID {
			t.Fatalf("%s took %v, %v", id, got, err)
		}
	}
	m := s.write("dave/d1", "bob", "p1", "new")
	s.says(m, "1 letter already waits there")
	s.contains(m.Note, "within the last hour: bob/desk#b2. They are other")
}

func TestALetterGivenBackWaitsAnHourForTheNextNotice(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "bob/b1"}
	s.open(open...)
	back := s.write("alice/a1", "bob/b1", "p1", "taken and given back")
	taken := take(t, s.b, "bob", "b1")
	if len(taken) != 1 {
		t.Fatal(taken)
	}
	if _, err := s.b.Renew(t.Context(), "bob", back.ID, taken[0].LeaseUntil, 600); err != nil {
		t.Fatal(err)
	}
	first := s.write("alice/a1", "bob/b1", "p1", "never taken")
	for range 7 {
		var lease int64
		if err := s.query(`SELECT lease_until FROM messages WHERE id = '`+back.ID+`'`, &lease); err != nil {
			t.Fatal(err)
		}
		s.now = s.now.Add(9 * time.Minute)
		if _, err := s.b.Renew(t.Context(), "bob", back.ID, lease, 600); err != nil {
			t.Fatal(err)
		}
		s.pass(0, open...)
	}
	if n := s.only("alice/a1"); n.Meta["messages"] != first.ID {
		t.Fatalf("notice = %+v", n)
	}
	told := s.now
	if err := s.b.Nack(t.Context(), "bob", back.ID); err != nil {
		t.Fatal(err)
	}
	s.minutes(59, open...)
	s.quietDesk("within an hour of the notice", "alice/a1")
	// A clock set back to before that notice doesn't hold the next one up.
	s.now = told.Add(-time.Second)
	s.pass(0, open...)
	if n := s.only("alice/a1"); n.Meta["messages"] != back.ID {
		t.Fatalf("notice = %+v", n)
	}
	s.minutes(120, open...)
	s.quietDesk("told already", "alice/a1")
}

func TestTheNextNoticeComesAnHourAfterTheLast(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "bob/b1"}
	s.open(open...)
	back := s.write("alice/a1", "bob/b1", "p1", "taken and given back")
	s.now = s.now.Add(59 * time.Minute)
	s.open(open...)
	if got := take(t, s.b, "bob", "b1"); len(got) != 1 {
		t.Fatal(got)
	}
	s.write("alice/a1", "bob/b1", "p1", "never taken")
	s.minutes(10, open...) // the claim has lapsed: the first letter waits again, and the notice names both
	if n := s.only("alice/a1"); !strings.HasPrefix(n.Meta["messages"], back.ID+",") {
		t.Fatalf("notice = %+v", n)
	}
	if err := s.exec(`UPDATE messages SET unread_told = 0 WHERE id = ?`, back.ID); err != nil {
		t.Fatal(err)
	}
	s.minutes(50, open...)
	s.quietDesk("within an hour of the notice", "alice/a1")
	s.minutes(20, open...)
	if n := s.only("alice/a1"); n.Meta["messages"] != back.ID {
		t.Fatalf("notice = %+v", n)
	}
}

func (s *shop) exec(q string, args ...any) error {
	raw, err := sql.Open("sqlite", "file:"+s.path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer raw.Close()
	_, err = raw.Exec(q, args...)
	return err
}

func TestTheHourGoesOnAcrossARestart(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "bob/b1"}
	s.open(open...)
	restart := func() { s.st.Close(); s.start() }
	m := s.write("alice/a1", "bob/b1", "p1", "one")
	s.minutes(40, open...)
	restart()
	s.minutes(20, open...)
	s.quietDesk("within the hour", "alice/a1")
	s.minutes(10, open...)
	restart() // with the notice stored and not yet read
	s.minutes(70, open...)
	if n := s.only("alice/a1"); n.Meta["messages"] != m.ID {
		t.Errorf("notice = %+v", n)
	}
	restart()
	s.minutes(70, open...)
	s.quietDesk("told before the restart", "alice/a1")
}

func TestTimeAsleepIsNoTimeUnread(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.open(open...)
	m := s.write("alice/a1", "bob/b1", "p1", "in the evening")
	s.minutes(20, open...)
	asleep := s.now
	s.now = s.now.Add(8 * time.Hour)
	s.b.Woke(asleep, s.now)
	s.b.QuietFor = 0
	s.pass(time.Minute, open...)
	s.quietDesk("just awake", "alice/a1")
	s.silent("just awake", s.write("dave/d1", "bob/b1", "p1", "in the morning"))
	s.minutes(30, open...)
	s.quietDesk("51 minutes awake", "alice/a1")
	s.minutes(10, open...)
	if n := s.only("alice/a1"); n.Meta["messages"] != m.ID {
		t.Errorf("notice = %+v", n)
	}
	// A letter from long before the sleep has lain there, though.
	s.now = s.now.Add(2 * time.Hour)
	s.b.Woke(s.now.Add(-time.Hour), s.now)
	s.open(open...)
	s.says(s.write("alice/a1", "bob/b1", "p1", "later"), "2 letters already wait there")
	s.minutes(0)
	s.pass(time.Second, open...)
	s.quietDesk("birdie only listens at first", "dave/d1")
}

func TestLettersFromBeforeAnUpgradeBringNoFlood(t *testing.T) {
	s := newShop(t)
	s.open("alice/a1", "dave/d1", "bob/b1")
	s.write("alice/a1", "bob/b1", "p1", "days old")
	s.now = s.now.Add(25 * time.Hour)
	s.open("alice/a1", "dave/d1", "bob/b1")
	fresh := s.write("dave/d1", "bob/b1", "p1", "from this morning")
	s.st.Close()
	// An older birdie knows no mark.
	for _, q := range []string{`DROP INDEX messages_waiting`, `DROP INDEX messages_taken`, `ALTER TABLE messages DROP COLUMN unread_told`} {
		if err := s.exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.start()
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.pass(time.Minute, open...)
	s.quietDesk("just upgraded", "alice/a1", "dave/d1")
	s.minutes(61, open...)
	if n := s.only("dave/d1"); n.Meta["messages"] != fresh.ID {
		t.Errorf("notice = %+v", n)
	}
	s.quietDesk("a letter from before yesterday", "alice/a1")
	// One that this birdie stored is told however late it can be.
	late := s.write("alice/a1", "carol", "p1", "just before a long weekend")
	s.pass(72*time.Hour, open...)
	if n := s.only("alice/a1"); n.Meta["messages"] != late.ID {
		t.Errorf("notice = %+v", n)
	}
}

// blindStore can't tell how things stand in a box, or can't mark letters.
type blindStore struct {
	bus.Store
	box, mark error
}

func (b blindStore) Box(ctx context.Context, m bus.Message, before, now time.Time) (bus.Box, error) {
	if b.box != nil {
		return bus.Box{}, b.box
	}
	return b.Store.Box(ctx, m, before, now)
}

func (b blindStore) MarkUnreadTold(ctx context.Context, m bus.Message) error {
	if b.mark != nil {
		return b.mark
	}
	return b.Store.MarkUnreadTold(ctx, m)
}

func TestASendStandsWhenBirdieCantLookOrMark(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.open(open...)
	s.write("dave/d1", "bob/b1", "p1", "one")
	s.now = s.now.Add(61 * time.Minute)
	s.open(open...)
	s.use(blindStore{Store: s.st, box: errors.New("disk trouble")})
	s.silent("blind", s.write("alice/a1", "bob/b1", "p1", "two"))
	s.use(blindStore{Store: s.st, mark: errors.New("disk trouble")})
	s.says(s.write("alice/a1", "bob/b1", "p1", "three"), "2 letters already wait there")
	s.use(s.st)
	s.minutes(61, open...)
	if n := s.only("alice/a1"); strings.Count(n.Meta["messages"], ",") != 1 {
		t.Errorf("notice = %+v", n)
	}
}

func TestManyLettersAreStillOneNotice(t *testing.T) {
	s := newShop(t)
	s.open("alice/a1", "bob/b1")
	var want []string
	for i := range 120 {
		want = append(want, s.write("alice/a1", "bob/b1", "p1", fmt.Sprint(i)).ID)
	}
	s.pass(61*time.Minute, "alice/a1", "bob/b1")
	if n := s.only("alice/a1"); !slices.Equal(strings.Split(n.Meta["messages"], ","), want) {
		t.Errorf("notice names %s", n.Meta["messages"])
	}
}

// lock holds the database's write lock, as another program can, until the
// function it returns is called.
func (s *shop) lock() (release func()) {
	s.Helper()
	raw, err := sql.Open("sqlite", "file:"+s.path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		s.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(`BEGIN IMMEDIATE`); err != nil {
		s.Fatal(err)
	}
	return func() {
		if _, err := raw.Exec(`ROLLBACK`); err != nil {
			s.Error(err)
		}
		raw.Close()
	}
}

// busyStore has another program lock the database just before a letter is marked.
type busyStore struct {
	bus.Store
	lock func()
}

func (b busyStore) MarkUnreadTold(ctx context.Context, m bus.Message) error {
	b.lock()
	return b.Store.MarkUnreadTold(ctx, m)
}

func TestABusyDatabaseDelaysNoSendAndLosesNoNotice(t *testing.T) {
	s := newShop(t)
	open := []string{"alice/a1", "dave/d1", "bob/b1"}
	s.open(open...)
	first := s.write("dave/d1", "bob/b1", "p1", "one")
	s.now = s.now.Add(61 * time.Minute)
	s.open(open...)
	var release func()
	s.use(busyStore{s.st, func() { release = s.lock() }})
	began := time.Now()
	m := s.write("alice/a1", "bob/b1", "p1", "two")
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("the send took %v", took)
	}
	s.says(m, "1 letter already waits there")
	if err := s.b.Sweep(t.Context()); err == nil {
		t.Error("the check wrote to a locked database")
	}
	release()
	s.use(s.st)
	s.quietDesk("nothing could be stored", "dave/d1")
	s.pass(time.Minute, open...)
	if n := s.only("dave/d1"); n.Meta["messages"] != first.ID {
		t.Errorf("notice = %+v", n)
	}
}

func TestAnAgentThatBirdieDeliversToHasNoBox(t *testing.T) {
	s := newShop(t)
	s.open("alice/a1")
	if err := s.st.SetAgentDelivery(t.Context(), "dave", "webhook"); err != nil {
		t.Fatal(err)
	}
	s.write("alice/a1", "dave", "p1", "one")
	s.now = s.now.Add(70 * time.Minute)
	s.open("alice/a1")
	s.silent("a webhook", s.write("alice/a1", "dave", "p1", "two"))
	s.minutes(70, "alice/a1")
	s.quietDesk("a webhook", "alice/a1")
}
