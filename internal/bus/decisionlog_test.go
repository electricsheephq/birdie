package bus_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func decisionLogBus(t *testing.T) (*bus.Bus, *store.SQLite, *sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	for _, name := range []string{"alice", "bob", "charlie", "eva"} {
		addAgent(t, st, name, nil)
	}
	b := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.LoopLimit = -1
	return b, st, raw, path
}

func runDecisionLog(t *testing.T, b *bus.Bus) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.RunDecisionLog(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func sendDecisionLogMail(t *testing.T, b *bus.Bus, from string, in bus.SendInput) bus.Message {
	t.Helper()
	m, err := b.Send(t.Context(), from, in)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func waitForDecisionLog(t *testing.T, raw *sql.DB, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var ok bool
		if err := raw.QueryRowContext(ctx, query, args...).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("decision log did not catch up: %s (%v)", query, args)
		case <-tick.C:
		}
	}
}

func decisionLogBarrier(t *testing.T, b *bus.Bus, raw *sql.DB) {
	t.Helper()
	m := sendDecisionLogMail(t, b, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: goodDecision})
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=?)", m.ID)
}

func TestDecisionLogRecordsStoredOwnerAsksInEveryMode(t *testing.T) {
	b, st, raw, _ := decisionLogBus(t)
	runDecisionLog(t, b)

	input := bus.SendInput{To: "eva", FromSession: "asking-session", Kind: "decision", Content: goodDecision}
	valid := sendDecisionLogMail(t, b, "alice", input)
	input.Content = withoutFormLine(goodDecision, "TARGET")
	incomplete := sendDecisionLogMail(t, b, "alice", input)
	input.Content = strings.Replace(goodDecision, "b324bb94", "main", 1)
	lint := sendDecisionLogMail(t, b, "alice", input)
	waitForDecisionLog(t, raw, "SELECT count(*)=3 FROM decisions")

	for _, tc := range []struct {
		m    bus.Message
		form string
	}{{valid, "ok"}, {incomplete, "incomplete"}, {lint, "lint"}} {
		var form, sender, session, recipient, thread, ask, options, recommend, target, door, undo, wait, confidence, gaps string
		var askedAt int64
		err := raw.QueryRow(`SELECT form, sender, from_session, recipient, thread_id, asked_at, ask,
			reply_options, recommend, target, door, undo, wait, confidence, gaps FROM decisions WHERE message_id=?`, tc.m.ID).
			Scan(&form, &sender, &session, &recipient, &thread, &askedAt, &ask, &options, &recommend, &target, &door, &undo, &wait, &confidence, &gaps)
		if err != nil || form != tc.form || sender != "alice" || session != "asking-session" || recipient != "eva" ||
			thread != tc.m.ThreadID || askedAt != tc.m.CreatedAt.UnixMilli() || !strings.HasPrefix(ask, "Allow 3 sequential") ||
			options != "yes | no" || !strings.HasPrefix(recommend, "yes, because") || !strings.HasPrefix(door, "two-way") ||
			strings.Contains(door, "UNDO") || !strings.HasPrefix(undo, "no copy is kept") || !strings.HasPrefix(wait, "holding") ||
			!strings.HasPrefix(confidence, "high, resting") || strings.Contains(confidence, "GAPS:") ||
			!strings.HasPrefix(gaps, "other lanes") || (target == "") != (tc.form == "incomplete") {
			t.Fatalf("logged %s form=%q ask=%q options=%q confidence=%q gaps=%q target=%q: %v", tc.m.ID, form, ask, options, confidence, gaps, target, err)
		}
	}

	setFormState(t, st, `{"mode":"enforce"}`)
	_, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Kind: "decision", Content: "refuse this ask"})
	if !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("enforce send: %v", err)
	}
	var stored int
	if err := raw.QueryRow("SELECT count(*) FROM messages WHERE content='refuse this ask'").Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("refused message was stored: %d, %v", stored, err)
	}
	for _, tc := range []struct{ from, to, kind string }{
		{"eva", "eva", "decision"},
		{"alice", "bob", "decision"},
		{"alice", "eva", "fyi"},
	} {
		sendDecisionLogMail(t, b, tc.from, bus.SendInput{To: tc.to, Kind: tc.kind, Content: "not an owner ask"})
	}
	decisionLogBarrier(t, b, raw)
	if err := raw.QueryRow("SELECT count(*) FROM decisions").Scan(&stored); err != nil || stored != 4 {
		t.Fatalf("unexpected decision rows: %d, %v", stored, err)
	}

	setFormState(t, st, `{"mode":"off","owners":["bob"]}`)
	off := sendDecisionLogMail(t, b, "alice", bus.SendInput{To: "bob", Kind: "decision", Content: "unchecked ask"})
	if off.Meta["form"] != "" {
		t.Fatalf("logging changed the off-mode message: %+v", off.Meta)
	}
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=? AND form='incomplete')", off.ID)
}

func TestDecisionLogMatchesDirectRepliesBeforeTheLatestThreadAsk(t *testing.T) {
	b, st, raw, path := decisionLogBus(t)
	addAgent(t, st, "dana", nil)
	setFormState(t, st, `{"owners":["eva","dana"]}`)
	runDecisionLog(t, b)
	thread := sendDecisionLogMail(t, b, "alice", bus.SendInput{To: "eva", Content: "start"}).ThreadID
	for _, to := range []string{"bob", "charlie", "dana"} {
		sendDecisionLogMail(t, b, "eva", bus.SendInput{To: to, ThreadID: thread, Content: "join"})
	}
	input := bus.SendInput{To: "eva", ThreadID: thread, Kind: "decision", Content: goodDecision}
	first := sendDecisionLogMail(t, b, "alice", input)
	middle := sendDecisionLogMail(t, b, "bob", input)
	last := sendDecisionLogMail(t, b, "charlie", input)
	sendDecisionLogMail(t, b, "dana", bus.SendInput{To: "alice", ThreadID: thread, Content: "not the addressed owner"})
	direct := sendDecisionLogMail(t, b, "eva", bus.SendInput{InReplyTo: first.ID, Content: "**decision:** yes @ repo #42\n**Approved:** canary\nNOT APPROVED: rollout\nlog: ADR\nprismwatch"})
	fallback := sendDecisionLogMail(t, b, "eva", bus.SendInput{To: "charlie", ThreadID: thread, Content: strings.Repeat("界", 202) + "\nlog: rule"})
	decisionLogBarrier(t, b, raw)
	for _, tc := range []struct {
		id, reply, verdict, approved, notApproved, tag string
		parsed                                         bool
	}{
		{first.ID, direct.ID, "yes", "canary", "rollout", "adr", true},
		{middle.ID, "", "", "", "", "", false},
		{last.ID, fallback.ID, strings.Repeat("界", 200), "", "", "rule", false},
	} {
		var reply, verdict, approved, notApproved, tag string
		var parsed bool
		err := raw.QueryRow(`SELECT coalesce(reply_id,''), verdict, verdict_parsed, approved, not_approved, log_tag
			FROM decisions WHERE message_id=?`, tc.id).Scan(&reply, &verdict, &parsed, &approved, &notApproved, &tag)
		if err != nil || reply != tc.reply || verdict != tc.verdict || parsed != tc.parsed ||
			approved != tc.approved || notApproved != tc.notApproved || tag != tc.tag {
			t.Fatalf("%s: reply=%q verdict=%q parsed=%v approved=%q not approved=%q tag=%q err=%v",
				tc.id, reply, verdict, parsed, approved, notApproved, tag, err)
		}
	}
	// A second reply to an answered ask is about that ask, so it answers no other.
	sendDecisionLogMail(t, b, "eva", bus.SendInput{InReplyTo: first.ID, Content: "later reply"})
	decisionLogBarrier(t, b, raw)
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=? AND answered_at IS NULL)", middle.ID)
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=? AND reply_id=? AND answered_at=?)",
		first.ID, direct.ID, direct.CreatedAt.UnixMilli())
	matches, err := store.SearchDecisions(t.Context(), path, []string{"prismwatch"}, 5)
	if err != nil || len(matches) != 1 || matches[0].MessageID != first.ID {
		t.Fatalf("answer was not indexed: %+v, %v", matches, err)
	}
	matches, err = store.SearchDecisions(t.Context(), path, []string{"why", "did", "we", "pick", "prismwatch"}, 5)
	if err != nil || len(matches) != 1 || matches[0].MessageID != first.ID {
		t.Fatalf("a question in words found %+v, %v", matches, err)
	}
}

func TestDecisionLogSupersedesUnansweredAsksAndSurvivesMessageDeletion(t *testing.T) {
	b, _, raw, path := decisionLogBus(t)
	runDecisionLog(t, b)
	in := bus.SendInput{To: "eva", Kind: "decision", Content: goodDecision + "\nRetentionmarker"}
	answered := sendDecisionLogMail(t, b, "alice", in)
	reply := sendDecisionLogMail(t, b, "eva", bus.SendInput{InReplyTo: answered.ID, Content: "Keep it. Retainedreply"})
	in.ThreadID, in.Content = answered.ThreadID, goodDecision
	old := sendDecisionLogMail(t, b, "alice", in)
	next := sendDecisionLogMail(t, b, "alice", in)
	latest := sendDecisionLogMail(t, b, "alice", in)
	waitForDecisionLog(t, raw, "SELECT count(*)=2 FROM decisions WHERE message_id IN (?,?) AND superseded_by=?", old.ID, next.ID, latest.ID)
	var superseded sql.NullString
	if err := raw.QueryRow("SELECT superseded_by FROM decisions WHERE message_id=?", answered.ID).Scan(&superseded); err != nil || superseded.Valid {
		t.Fatalf("answered ask superseded: %+v, %v", superseded, err)
	}
	if _, err := raw.Exec("DELETE FROM messages WHERE id IN (?,?)", answered.ID, reply.ID); err != nil {
		t.Fatal(err)
	}
	matches, err := store.SearchDecisions(t.Context(), path, []string{"retentionmarker", "retainedreply"}, 5)
	if err != nil || len(matches) != 1 || matches[0].MessageID != answered.ID || matches[0].Verdict != reply.Content {
		t.Fatalf("deleted messages lost their searchable decision: %+v, %v", matches, err)
	}
}

func TestDecisionLogBackfillsOldMessagesOnce(t *testing.T) {
	b, st, raw, _ := decisionLogBus(t)
	at := time.Now().Add(-time.Hour)
	for _, m := range []bus.Message{
		{ID: "older", ThreadID: "historical", From: "alice", To: "eva", Content: goodDecision, Meta: map[string]string{"kind": "decision"}},
		{ID: "newer", ThreadID: "historical", From: "bob", To: "eva", Content: "historical question", Meta: map[string]string{"kind": "decision"}},
		{ID: "answer", ThreadID: "historical", From: "eva", To: "alice", InReplyTo: "older", Content: "DECISION: yes @ target"},
	} {
		m.CreatedAt, m.Status = at, bus.StatusDelivered
		if err := st.InsertMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	stop := runDecisionLog(t, b)
	decisionLogBarrier(t, b, raw)
	stop()
	waitForDecisionLog(t, raw, "SELECT count(*)=3 FROM decisions")
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id='older' AND reply_id='answer' AND form='ok')")
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id='newer' AND answered_at IS NULL)")

	if _, err := raw.Exec(`
		CREATE TABLE log_writes (operation TEXT);
		CREATE TRIGGER count_log_insert AFTER INSERT ON decisions BEGIN INSERT INTO log_writes VALUES ('insert'); END;
		CREATE TRIGGER count_log_update AFTER UPDATE ON decisions BEGIN INSERT INTO log_writes VALUES ('update'); END;`); err != nil {
		t.Fatal(err)
	}
	restarted := bus.New(st, slog.Default())
	stop = runDecisionLog(t, restarted)
	decisionLogBarrier(t, restarted, raw)
	stop()
	var changes int
	if err := raw.QueryRow("SELECT count(*) FROM log_writes").Scan(&changes); err != nil || changes != 1 {
		t.Fatalf("expected just the new barrier row after replay, got %d writes: %v", changes, err)
	}
}

type failingDecisionStore struct {
	bus.Store
	entered, release chan struct{}
}

func (s *failingDecisionStore) InsertDecision(ctx context.Context, d bus.DecisionAsk) error {
	select {
	case <-s.entered:
		return s.Store.InsertDecision(ctx, d)
	default:
		close(s.entered)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return errors.New("test log write failed")
	}
}

func TestDecisionLogFailureDoesNotDelayOrFailTheSend(t *testing.T) {
	_, st, raw, _ := decisionLogBus(t)
	failing := &failingDecisionStore{Store: st, entered: make(chan struct{}), release: make(chan struct{})}
	var logs bytes.Buffer
	b := bus.New(failing, slog.New(slog.NewTextHandler(&logs, nil)))
	stop := runDecisionLog(t, b)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: goodDecision})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-failing.entered:
	case <-ctx.Done():
		t.Fatal("the log write did not start")
	}
	inbox, err := b.Receive(ctx, "eva", "", 0)
	if err != nil || len(inbox) != 1 || inbox[0].ID != m.ID || inbox[0].Content != goodDecision {
		t.Fatalf("send did not reach inbox while log was blocked: %+v, %v", inbox, err)
	}
	close(failing.release)
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=?)", m.ID)
	stop()
	if !strings.Contains(logs.String(), "test log write failed") {
		t.Fatalf("missing log failure: %s", logs.String())
	}
}

func TestADirectReplyReplacesAThreadMessageTakenAsTheAnswer(t *testing.T) {
	b, st, raw, _ := decisionLogBus(t)
	stop := runDecisionLog(t, b)
	thread := sendDecisionLogMail(t, b, "alice", bus.SendInput{To: "eva", Content: "start"}).ThreadID
	for _, to := range []string{"bob", "charlie"} {
		sendDecisionLogMail(t, b, "eva", bus.SendInput{To: to, ThreadID: thread, Content: "join"})
	}
	older := sendDecisionLogMail(t, b, "charlie", bus.SendInput{To: "eva", ThreadID: thread, Kind: "decision", Content: goodDecision})
	ask := sendDecisionLogMail(t, b, "alice", bus.SendInput{To: "eva", ThreadID: thread, Kind: "decision", Content: goodDecision})
	aside := sendDecisionLogMail(t, b, "eva", bus.SendInput{To: "bob", ThreadID: thread, Content: "bob, can you check alice's numbers first?"})
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=? AND reply_id=?)", ask.ID, aside.ID)
	direct := sendDecisionLogMail(t, b, "eva", bus.SendInput{InReplyTo: ask.ID, Content: "DECISION: yes @ repo #1"})
	answered := "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=? AND reply_id=? AND verdict='yes' AND verdict_parsed)"
	waitForDecisionLog(t, raw, answered, ask.ID, direct.ID)
	sendDecisionLogMail(t, b, "eva", bus.SendInput{InReplyTo: ask.ID, Content: "DECISION: no @ repo #1"})
	decisionLogBarrier(t, b, raw)
	stop()
	// The daemon reads all of history again when it starts: the result must not change.
	restarted := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop = runDecisionLog(t, restarted)
	decisionLogBarrier(t, restarted, raw)
	stop()
	waitForDecisionLog(t, raw, answered, ask.ID, direct.ID)
	waitForDecisionLog(t, raw, "SELECT EXISTS(SELECT 1 FROM decisions WHERE message_id=? AND answered_at IS NULL)", older.ID)
}

func TestReceivingWhileTheLogBackfillsNeverFails(t *testing.T) {
	b, st, raw, _ := decisionLogBus(t)
	at := time.Now().Add(-time.Hour)
	const history = 400
	for i := range history {
		m := bus.Message{ID: fmt.Sprintf("old%04d", i), ThreadID: fmt.Sprintf("old%d", i%40), From: "alice", To: "eva",
			Content: goodDecision, CreatedAt: at, Status: bus.StatusDelivered, Meta: map[string]string{"kind": "decision"}}
		if err := st.InsertMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	var failures atomic.Int64
	var rounds int
	runDecisionLog(t, b)
	// The race detector makes the backfill slow on CI runners; the test is about errors, not speed.
	deadline := time.Now().Add(2 * time.Minute)
	for done := false; !done; rounds++ {
		sendDecisionLogMail(t, b, "bob", bus.SendInput{To: "charlie", Content: "status"})
		if _, err := b.Receive(t.Context(), "charlie", "", 0); err != nil {
			failures.Add(1)
		}
		if err := raw.QueryRow("SELECT count(*) >= ? FROM decisions", history).Scan(&done); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("backfill did not finish")
		}
	}
	if n := failures.Load(); n != 0 {
		t.Fatalf("%d of %d receives failed while the log was written", n, rounds)
	}
}
