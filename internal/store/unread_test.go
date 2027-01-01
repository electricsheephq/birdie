package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func unreadQuery(now time.Time) bus.UnreadQuery {
	return bus.UnreadQuery{Now: now, Before: now.Add(-bus.UnreadAfter), LiveSince: now.Add(-bus.SessionTTL), Forget: now.Add(-24 * time.Hour)}
}

func unreadLetter(id, session string, at time.Time) bus.Message {
	return bus.Message{ID: id, ThreadID: "t" + id, From: "alice", FromSession: "a1", To: "bob", ToSession: session, Content: "hello", Status: bus.StatusQueued, CreatedAt: at}
}

func TestAskingForUnreadLettersWritesNothingWhenNoneIsDue(t *testing.T) {
	st, raw := refusalStore(t)
	ctx, now := context.Background(), time.Now()
	if err := st.CreateAgent(ctx, bus.Agent{Name: "bob", Delivery: bus.DeliveryPull}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMessage(ctx, unreadLetter("m1", "", now.Add(-59*time.Minute))); err != nil {
		t.Fatal(err)
	}
	before := number(t, raw, `PRAGMA data_version`)
	for range 3 {
		got, err := st.TellUnread(ctx, unreadQuery(now), func([]bus.HeldMessage, bus.Box) bus.Message { t.Error("built a notice"); return bus.Message{} })
		if len(got) != 0 || err != nil {
			t.Fatalf("got %+v, %v", got, err)
		}
	}
	if after := number(t, raw, `PRAGMA data_version`); after != before {
		t.Error("asking wrote to the database")
	}
}

func TestAnUnreadNoticeAndItsMarksAreStoredTogether(t *testing.T) {
	st, raw := refusalStore(t)
	ctx, now := context.Background(), time.Now()
	if err := st.CreateAgent(ctx, bus.Agent{Name: "bob", Delivery: bus.DeliveryPull}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMessage(ctx, unreadLetter("m1", "", now.Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	build := func([]bus.HeldMessage, bus.Box) bus.Message {
		return bus.Message{ID: "notice", ThreadID: "tm1", InReplyTo: "m1", From: bus.SystemSender, To: "alice", ToSession: "a1", Status: bus.StatusQueued, CreatedAt: now}
	}
	const marks = `SELECT unread_told FROM messages WHERE id = 'm1'`
	for _, step := range []struct {
		trigger        string
		marks, notices int
	}{
		{`CREATE TRIGGER broken BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`, 0, 0},
		{`DROP TRIGGER broken; CREATE TRIGGER broken BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`, 0, 0},
		{`DROP TRIGGER broken`, 1, 1},
	} {
		if _, err := raw.Exec(step.trigger); err != nil {
			t.Fatal(err)
		}
		got, err := st.TellUnread(ctx, unreadQuery(now), build)
		if (err == nil) != (step.notices == 1) || len(got) != step.notices {
			t.Fatalf("%s: got %+v, %v", step.trigger, got, err)
		}
		if m, n := number(t, raw, marks), number(t, raw, `SELECT COUNT(*) FROM messages WHERE id = 'notice'`); m != step.marks || n != step.notices {
			t.Errorf("%s: %d marks and %d notices", step.trigger, m, n)
		}
	}
}

// A send looks at one box: however long the history and the other boxes are,
// it reads only that box's own waiting letters.
func TestLookingIntoABoxUsesTheIndexes(t *testing.T) {
	_, raw := refusalStore(t)
	for _, q := range []string{store.OldQuery, store.BoxQuery, store.TakersQuery} {
		args := make([]any, strings.Count(q, "?"))
		for i := range args {
			args[i] = 0
		}
		rows, err := raw.Query(`EXPLAIN QUERY PLAN `+q, args...)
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
			if strings.Contains(step, " m ") && !strings.Contains(step, "(recipient=? AND to_session=?") || strings.HasPrefix(step, "SCAN m") {
				t.Errorf("reads more than the box: %s", step)
			}
		}
		rows.Close()
		if strings.Contains(plan, "messages_waiting") != (q != store.TakersQuery) || strings.Contains(plan, "messages_taken") != (q != store.OldQuery) {
			t.Errorf("the plan is\n%s", plan)
		}
	}
}

// Run with -bench Box: the send's look into a box, in a database of 100,000
// messages, against storing the letter itself.
func BenchmarkBox(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	ctx, now := context.Background(), time.Now()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		b.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100000)
		INSERT INTO messages (id, thread_id, sender, recipient, content, status, created_at, delivered_at, to_session, taken_by, priority)
		SELECT 'm' || i, 't' || i, 'alice', 'bob', hex(zeroblob(2000)), CASE WHEN i <= 500 THEN 'queued' ELSE 'delivered' END, i,
			CASE WHEN i > 500 THEN i END, 'b' || (i % 5), 'b' || (i % 5), 1 FROM n`); err != nil {
		b.Fatal(err)
	}
	m := unreadLetter("new", "b1", now)
	b.Run("look", func(b *testing.B) {
		for b.Loop() {
			if box, err := st.Box(ctx, m, now, now); err != nil || box.Waiting != 100 {
				b.Fatal(box, err)
			}
		}
	})
	i := 0
	b.Run("store", func(b *testing.B) {
		for b.Loop() {
			i++
			m.ID, m.ToSession = fmt.Sprint("new", i), "elsewhere"
			if err := st.InsertMessage(ctx, m); err != nil {
				b.Fatal(err)
			}
		}
	})
}
