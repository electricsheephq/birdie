package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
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
	if err := st.AddRefusal(ctx, bus.Refusal{At: time.Now(), From: "alice", To: "bob", ToSession: "other"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := number(t, raw, `PRAGMA data_version`)
	for range 3 {
		m, err := st.TellRefused(ctx, "bob", "b1", func([]bus.Refusal) bus.Message { t.Error("built a notice"); return bus.Message{} })
		if m != nil || err != nil {
			t.Fatalf("got %+v, %v", m, err)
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
	if err := st.AddRefusal(ctx, bus.Refusal{At: now, From: "alice", To: "bob", ToSession: "b1", Subject: "hi"}, now); err != nil {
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
	if err := st.ForgetRefusals(ctx, now.Add(time.Minute)); err != nil {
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
	if err := st.AddRefusal(ctx, bus.Refusal{At: now, From: "alice", To: "bob", ToSession: "b1"}, now); err != nil {
		t.Error(err)
	}
	if err := st.TellClosed(ctx, "lead", []bus.Session{{Agent: "bob", ID: "b1", LastSeen: now}}, bus.Message{ID: "msg_2", ThreadID: "thr_2", CreatedAt: now}); err != nil {
		t.Error(err)
	}
}
