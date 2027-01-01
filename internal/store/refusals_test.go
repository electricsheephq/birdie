package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func refusalStore(t *testing.T) (*store.SQLite, *sql.DB) {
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
	raw.SetMaxOpenConns(1) // data_version compares within one connection
	t.Cleanup(func() { raw.Close() })
	return st, raw
}

func number(t *testing.T, db *sql.DB, q string) (n int) {
	t.Helper()
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAskingForRefusalsWritesNothingWhenThereAreNone(t *testing.T) {
	st, raw := refusalStore(t)
	ctx := context.Background()
	for _, r := range []bus.Refusal{{ToSession: "other"}, {Asked: "nobody"}} { // the second lies there for 30 days
		r.At, r.From, r.To = time.Now(), "alice", "bob"
		if err := st.AddRefusal(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	before := number(t, raw, `PRAGMA data_version`)
	for range 3 {
		if own, alone, err := st.Untold(ctx, "bob", "b1"); own || alone || err != nil {
			t.Fatalf("got %v, %v, %v", own, alone, err)
		}
	}
	if after := number(t, raw, `PRAGMA data_version`); after != before {
		t.Error("asking wrote to the database")
	}
}

// A notice that can't be stored leaves its refusals untold, and a letter to a
// role that can't be stored leaves no mark.
func TestMarksAndNoticesAreStoredTogether(t *testing.T) {
	st, raw := refusalStore(t)
	ctx, now := context.Background(), time.Now()
	taken := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", To: "bob", Content: "x", Status: bus.StatusQueued, CreatedAt: now}
	if err := st.InsertMessage(ctx, taken); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRefusal(ctx, bus.Refusal{At: now, From: "alice", To: "bob", ToSession: "b1", Subject: "hi"}); err != nil {
		t.Fatal(err)
	}
	if m, err := st.TellRefused(ctx, "bob", "b1", func([]bus.Refusal) bus.Message { return taken }); err == nil || m != nil {
		t.Fatalf("a second msg_1 was stored: %+v", m)
	}
	if number(t, raw, `SELECT COUNT(*) FROM refusals WHERE told = 0`) != 1 {
		t.Error("the refusal counts as told")
	}
	closed := []bus.Session{{Agent: "bob", ID: "b1", LastSeen: now, EndedAt: now}}
	if err := st.TellClosed(ctx, "lead", closed, taken); err == nil {
		t.Fatal("a second msg_1 was stored")
	}
	lead := bus.Role{Name: "lead", Agent: "carol", Session: "c1"}
	if stops, _, err := st.ClosedTold(ctx, lead, now); len(stops) != 0 || err != nil {
		t.Errorf("marked as told: %v, %v", stops, err)
	}
	fresh := taken
	fresh.ID = "msg_2"
	if m, err := st.TellRefused(ctx, "bob", "b1", func(r []bus.Refusal) bus.Message { return fresh }); err != nil || m == nil {
		t.Errorf("the next try: %+v, %v", m, err)
	}
	fresh.ID, fresh.To, fresh.ToSession = "msg_3", "carol", "c1"
	if err := st.TellClosed(ctx, "lead", closed, fresh); err != nil {
		t.Fatal(err)
	}
	if stops, last, err := st.ClosedTold(ctx, lead, now); err != nil || len(stops) != 1 || last.UnixMilli() != now.UnixMilli() {
		t.Errorf("not marked as told: %v at %v, %v", stops, last, err)
	}
	if err := st.ForgetRefusals(ctx, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if n := number(t, raw, `SELECT (SELECT COUNT(*) FROM refusals) + (SELECT COUNT(*) FROM closed_told)`); n != 0 {
		t.Errorf("%d old rows are left", n)
	}
}

// A database from before the tables gets them, and keeps what it had.
func TestAnOlderDatabaseGetsTheRefusalTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus.db")
	ctx, now := context.Background(), time.Now()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMessage(ctx, bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", To: "bob", Content: "kept", Status: bus.StatusQueued, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TABLE refusals; DROP TABLE closed_told`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if st, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if m, err := st.GetMessage(ctx, "msg_1"); err != nil || m.Content != "kept" {
		t.Errorf("the old message: %+v, %v", m, err)
	}
	if err := st.AddRefusal(ctx, bus.Refusal{At: now, From: "alice", To: "bob", ToSession: "b1"}); err != nil {
		t.Error(err)
	}
	if err := st.TellClosed(ctx, "lead", []bus.Session{{Agent: "bob", ID: "b1", LastSeen: now}}, bus.Message{ID: "msg_2", ThreadID: "thr_2", CreatedAt: now}); err != nil {
		t.Error(err)
	}
}

// The refusals table as the birdie before this one made it, with letters in
// it: the tables exist already, so only the migration can add what is new.
func TestADatabaseWithRefusalsGetsWhatIsNewAndKeepsThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	const insert = `INSERT INTO refusals (at, sender, from_session, recipient, to_session, stopped_at, kind, priority, subject) VALUES (?, 'alice', 'a1', 'bob', 'b1', ?, '', '', ?)`
	now := time.Now().Truncate(time.Millisecond)
	if _, err := raw.Exec(`CREATE TABLE refusals (id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, sender TEXT NOT NULL, from_session TEXT NOT NULL,
			recipient TEXT NOT NULL, to_session TEXT NOT NULL, stopped_at INTEGER NOT NULL, kind TEXT NOT NULL, priority TEXT NOT NULL, subject TEXT NOT NULL, told INTEGER NOT NULL DEFAULT 0);
		CREATE INDEX refusals_session ON refusals(recipient, to_session, told);
		CREATE TABLE closed_told (agent TEXT NOT NULL, session TEXT NOT NULL, role TEXT NOT NULL, stopped_at INTEGER NOT NULL, told_at INTEGER NOT NULL,
			message_id TEXT NOT NULL, PRIMARY KEY (agent, session, role));
		INSERT INTO closed_told VALUES ('bob', 'b1', 'lead', 1, 1, 'msg_1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(insert, now.UnixMilli(), now.UnixMilli(), "kept"); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := raw.Exec(insert, now.UnixMilli(), now.UnixMilli(), "by the older one"); err != nil {
		t.Fatalf("the older birdie can't write any more: %v", err)
	}
	if err := st.AddRefusal(ctx, bus.Refusal{At: now, From: "alice", To: "bob", Subject: "new", StoppedAt: now}); err != nil {
		t.Fatal(err)
	}
	if own, alone, err := st.Untold(ctx, "bob", "b1"); !own || !alone || err != nil {
		t.Errorf("untold: %v, %v, %v", own, alone, err)
	}
	if got, err := st.RefusedByNobody(ctx); err != nil || len(got) != 1 || got[0].Subject != "new" || !got[0].StoppedAt.Equal(now) {
		t.Errorf("for no session: %+v, %v", got, err)
	}
	if _, err := st.TellRefused(ctx, "bob", "b1", func(r []bus.Refusal) bus.Message {
		if len(r) != 2 || r[0].Subject != "kept" || r[1].Subject != "by the older one" {
			t.Errorf("for the session: %+v", r)
		}
		return bus.Message{ID: "msg_2", ThreadID: "thr_2", CreatedAt: now}
	}); err != nil {
		t.Error(err)
	}
	if n := number(t, raw, `SELECT COUNT(*) FROM closed_told`); n != 1 {
		t.Errorf("%d marks", n)
	}
	if n := number(t, raw, `SELECT COUNT(*) FROM refusals WHERE told = 1 AND notice = 'msg_2' AND times = 1`); n != 2 {
		t.Errorf("%d letters with their notice", n)
	}
}

// A heartbeat asks the first, and a check the second for each letter that is
// news. Neither reads the letters it isn't about.
func TestLooksForRefusalsUseTheIndexes(t *testing.T) {
	_, raw := refusalStore(t)
	for q, want := range map[string][]string{
		store.UntoldQuery:     {"refusals_session (recipient=? AND to_session=? AND told=?)", "refusals_nobody (recipient=? AND asked=? AND told=?)"},
		store.GotThroughQuery: {"SEARCH r USING INTEGER PRIMARY KEY (rowid=?)", "messages_sent (sender=? AND from_session=? AND seq>?)"},
	} {
		rows, err := raw.Query(`EXPLAIN QUERY PLAN `+q, "x", "y")
		if err != nil {
			rows, err = raw.Query(`EXPLAIN QUERY PLAN `+q, 1)
		}
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, x int
			var step string
			if err := rows.Scan(&id, &parent, &x, &step); err != nil {
				t.Fatal(err)
			}
			plan += step + "\n"
		}
		rows.Close()
		for _, w := range want {
			if !strings.Contains(plan, w) {
				t.Errorf("%s is missing in:\n%s", w, plan)
			}
		}
		if strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN r") {
			t.Errorf("reads more than it needs:\n%s", plan)
		}
	}
}

// Rows from before the count say by their priority and kind what was urgent.
func TestAnOlderRowStillCountsAsUrgent(t *testing.T) {
	ctx, st, now := t.Context(), open(t), time.Now()
	for i, r := range []bus.Refusal{{Priority: "p1"}, {Kind: "question"}, {Priority: "p3", Kind: "fyi"}} {
		r.At, r.StoppedAt, r.From, r.To, r.ToSession, r.Subject = now, now, "alice", "bob", "b1", string(rune('a'+i))
		if err := st.AddRefusal(ctx, r); err != nil { // Urgent stays 0, as in a column just added
			t.Fatal(err)
		}
	}
	w, err := st.Wanted(ctx, "bob", "b1", now.Add(-time.Hour), now)
	if err != nil || w.Refused != 3 || w.Urgent != 2 {
		t.Fatalf("wanted = %+v, %v", w, err)
	}
	// The first of them refused twice more, and one of those times urgent.
	for _, urgent := range []int{1, 0} {
		if err := st.AddRefusal(ctx, bus.Refusal{At: now, StoppedAt: now, From: "alice", To: "bob", ToSession: "b1", Subject: "a", Urgent: urgent}); err != nil {
			t.Fatal(err)
		}
	}
	if w, err = st.Wanted(ctx, "bob", "b1", now.Add(-time.Hour), now); err != nil || w.Refused != 5 || w.Urgent != 3 {
		t.Fatalf("after two repeats: wanted = %+v, %v", w, err)
	}
}
