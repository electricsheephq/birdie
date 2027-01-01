package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func oldMessageDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bus.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE messages (
	seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, thread_id TEXT NOT NULL,
	in_reply_to TEXT NOT NULL DEFAULT '', sender TEXT NOT NULL, recipient TEXT NOT NULL, content TEXT NOT NULL,
	meta TEXT NOT NULL DEFAULT '{}', status TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '', next_attempt_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL, delivered_at INTEGER);
INSERT INTO messages (id, thread_id, sender, recipient, content, status, created_at)
VALUES ('msg_old', 'thr_old', 'a', 'b', 'hello', 'queued', 1);`); err != nil {
		t.Fatal(err)
	}
	return path
}

// A database from before sessions existed must open and keep its messages.
func TestOpenUpgradesOldDatabase(t *testing.T) {
	path := oldMessageDatabase(t)
	for range 2 { // opening again must not try to add the columns twice
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		m, err := st.GetMessage(context.Background(), "msg_old")
		if err != nil || m.Content != "hello" || m.ToSession != "" {
			t.Fatalf("m = %+v, %v", m, err)
		}
		st.Close()
		raw, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		var priority int
		err = raw.QueryRow("SELECT priority FROM messages WHERE id = 'msg_old'").Scan(&priority)
		raw.Close()
		if err != nil || priority != -1 {
			t.Fatalf("old row priority = %d, %v, want -1", priority, err)
		}
	}
}

func TestOpeningAnOlderDatabaseAddsTheAckColumns(t *testing.T) {
	path := oldMessageDatabase(t)
	ctx := t.Context()
	readAck := func(wantAt int64, wantNote string) {
		t.Helper()
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		var at int64
		var note string
		err = raw.QueryRowContext(ctx, `SELECT acked_at, ack_note FROM messages WHERE id = 'msg_old'`).Scan(&at, &note)
		if err != nil || at != wantAt || note != wantNote {
			t.Fatalf("stored acknowledgement = %d, %q, %v; want %d, %q", at, note, err, wantAt, wantNote)
		}
	}
	for range 2 {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		st.Close()
		readAck(0, "")
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Truncate(time.Millisecond)
	err = st.MarkDelivered(ctx, "msg_old", at)
	if err == nil {
		err = st.MarkAcked(ctx, "msg_old", "b", "", "seen", at)
	}
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	readAck(at.UnixMilli(), "seen")
}

func TestAnOldDeliveryDoesNotSupplyDeadlineConsentAfterMigration(t *testing.T) {
	path := oldMessageDatabase(t)
	ctx := t.Context()
	at := time.Date(2030, 7, 10, 12, 0, 0, 0, time.UTC)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.ExecContext(ctx, `UPDATE messages SET status = 'delivered', created_at = ?, delivered_at = ?,
		meta = json_object('proceed_at', ?) WHERE id = 'msg_old'`,
		at.Add(-time.Hour).UnixMilli(), at.Add(-bus.MinNotice).UnixMilli(), at.Format(time.RFC3339))
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, name := range []string{"a", "b"} {
		if err := st.CreateAgent(ctx, bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"),
			Delivery: bus.DeliveryPull, CreatedAt: at.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	b := bus.New(st, nil)
	b.Now = func() time.Time { return at.Add(time.Minute) }
	rows, err := b.ThreadWithReceipts(ctx, "thr_old", "a")
	const want = "passed, nothing shows the recipient saw the deadline: not consent"
	if err != nil || len(rows) != 1 || rows[0].Receipt == nil || rows[0].Receipt.Deadline != want {
		t.Fatalf("migrated thread = %+v, %v, want deadline %q", rows, err, want)
	}
}

func TestAnAcknowledgementMustPassEveryGuard(t *testing.T) {
	const (
		recipient     = "recipient"
		sender        = "sender"
		wrongSession  = "only the session that received this message can acknowledge it"
		unseenMessage = "this message hasn't been shown to you yet"
		questionNote  = "an ack can't ask a question; send a message"
	)
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	b := bus.New(st, nil)

	for _, tc := range []struct {
		name, status, takenBy, toSession, fromSession string
		from, to, session, note                       string
		wantErr                                       error
		wantText                                      string
	}{
		{"The taker can acknowledge", bus.StatusDelivered, "B", "A", "", sender, recipient, "B", "", nil, ""},
		{"The addressed session cannot override the taker", bus.StatusDelivered, "B", "A", "", sender, recipient, "A", "", bus.ErrForbidden, wrongSession},
		{"The addressed session can acknowledge without a taker", bus.StatusDelivered, "", "A", "", sender, recipient, "A", "", nil, ""},
		{"A sessionless reader can acknowledge without a taker", bus.StatusDelivered, "", "A", "", sender, recipient, "", "", nil, ""},
		{"The sending session cannot acknowledge mail taken by another session", bus.StatusDelivered, "B", "A", "A", recipient, recipient, "A", "", bus.ErrForbidden, wrongSession},
		{"The sending session cannot acknowledge even as the taker", bus.StatusDelivered, "A", "A", "A", recipient, recipient, "A", "", bus.ErrForbidden, wrongSession},
		{"A sessionless reader cannot acknowledge same-agent mail", bus.StatusDelivered, "", "", "A", recipient, recipient, "", "", bus.ErrForbidden, wrongSession},
		{"A claimed message cannot be acknowledged", bus.StatusClaimed, "B", "A", "", sender, recipient, "B", "", bus.ErrForbidden, unseenMessage},
		{"An expired message cannot be acknowledged", bus.StatusExpired, "B", "A", "", sender, recipient, "B", "", bus.ErrForbidden, unseenMessage},
		{"A failed message cannot be acknowledged", bus.StatusFailed, "B", "A", "", sender, recipient, "B", "", bus.ErrForbidden, unseenMessage},
		{"A returned message cannot be acknowledged by its former taker", bus.StatusQueued, "B", "A", "", sender, recipient, "B", "", bus.ErrForbidden, unseenMessage},
		{"A replied message can be acknowledged", bus.StatusReplied, "B", "A", "", sender, recipient, "B", "", nil, ""},
		{"A notice of one's own needs no acknowledgement", bus.StatusDelivered, "B", "A", "", bus.SystemSender, recipient, "B", "", bus.ErrInvalid, "birdie notices need no acknowledgement"},
		{"Another agent's notice is not found", bus.StatusDelivered, "B", "A", "", bus.SystemSender, "other", "B", "", bus.ErrNotFound, ""},
		{"A missing message is not found", "", "", "", "", "", "", "B", "", bus.ErrNotFound, ""},
		{"A note ending in a question mark is refused", bus.StatusDelivered, "B", "A", "", sender, recipient, "B", "done; should I also bump it?", bus.ErrInvalid, questionNote},
		{"A note ending in a full-width question mark is refused", bus.StatusDelivered, "B", "A", "", sender, recipient, "B", "done？  ", bus.ErrInvalid, questionNote},
		{"A statement can be used as a note", bus.StatusDelivered, "B", "A", "", sender, recipient, "B", "done.", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id := t.Name()
			if tc.status != "" {
				_, err := raw.ExecContext(ctx, `INSERT INTO messages
					(id, thread_id, status, taken_by, to_session, from_session, sender, recipient, content, created_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'update', 1)`,
					id, id, tc.status, tc.takenBy, tc.toSession, tc.fromSession, tc.from, tc.to)
				if err != nil {
					t.Fatal(err)
				}
			}
			err := b.Acknowledge(ctx, recipient, tc.session, id, tc.note)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("acknowledge = %v, want %v", err, tc.wantErr)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("acknowledge = %v, want %q", err, tc.wantText)
			}
		})
	}
}

func TestSentListsOnlyTheCallingSessionsMail(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		id, from, session, status string
		age                       time.Duration
	}{
		{"old", "sender", "desk", bus.StatusQueued, 3 * time.Hour},
		{"queued", "sender", "desk", bus.StatusQueued, time.Hour},
		{"claimed", "sender", "desk", bus.StatusClaimed, 0},
		{"delivered", "sender", "desk", bus.StatusDelivered, 0},
		{"another-session", "sender", "other", bus.StatusQueued, 0},
		{"another-agent", "peer", "desk", bus.StatusQueued, 0},
	} {
		m := bus.Message{ID: row.id, ThreadID: "thread", From: row.from, FromSession: row.session, To: "recipient", Status: row.status, CreatedAt: now.Add(-row.age)}
		if err := st.InsertMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		hours time.Duration
		open  bool
		limit int
		ids   []string
	}{
		{"all", 4, false, 10, []string{"delivered", "claimed", "queued", "old"}},
		{"since", 1, false, 10, []string{"delivered", "claimed", "queued"}},
		{"open", 1, true, 10, []string{"claimed", "queued"}},
		{"limit", 4, false, 1, []string{"delivered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs, err := st.Sent(t.Context(), "sender", "desk", now.Add(-tc.hours*time.Hour), tc.open, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, m := range msgs {
				if m.Trace == nil {
					t.Fatalf("missing trace for %s", m.ID)
				}
				ids = append(ids, m.ID)
			}
			if !slices.Equal(ids, tc.ids) {
				t.Fatalf("sent IDs = %v, want %v", ids, tc.ids)
			}
		})
	}
}

func TestOpeningAnOlderDatabaseAddsTheSentIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus.db")
	ctx := t.Context()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	row := bus.Message{ID: "prior", ThreadID: "thread", From: "sender", FromSession: "desk", To: "recipient", Status: bus.StatusQueued, Content: "saved", CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
	err = st.InsertMessage(ctx, row)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(`DROP INDEX IF EXISTS messages_sent`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := st.Sent(ctx, row.From, row.FromSession, row.CreatedAt, false, 2)
		st.Close()
		if err != nil || len(msgs) != 1 || msgs[0].ID != row.ID || msgs[0].Content != row.Content || !msgs[0].CreatedAt.Equal(row.CreatedAt) {
			t.Fatalf("reopened rows = %+v, %v", msgs, err)
		}
		var count int
		if err := raw.QueryRow(`SELECT COUNT(*) FROM pragma_index_list('messages') WHERE name = 'messages_sent'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("sent index count = %d, %v; want 1", count, err)
		}
	}
	rows, err := raw.QueryContext(ctx, `PRAGMA index_info(messages_sent)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var seq, cid int
		var name string
		if err := rows.Scan(&seq, &cid, &name); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"sender", "from_session", "seq"}; !slices.Equal(columns, want) {
		t.Fatalf("sent index columns = %v, want %v", columns, want)
	}
}

func TestOpeningADecisionLogFromAnEarlierBuildAddsItsAnswerColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`ALTER TABLE decisions DROP COLUMN answer_direct; ALTER TABLE decisions DROP COLUMN displaced_reply`); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('decisions') WHERE name IN ('answer_direct', 'displaced_reply')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("answer columns after reopening: %d, %v", n, err)
	}
}

func TestOpeningAnOlderDatabaseAddsWhatSessionsAndRolesSay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_, err = raw.Exec(`
CREATE TABLE sessions (agent TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL DEFAULT '', cwd TEXT NOT NULL DEFAULT '', tier TEXT NOT NULL DEFAULT 'pull',
	active_at INTEGER NOT NULL, last_seen INTEGER NOT NULL, PRIMARY KEY (agent, id));
CREATE TABLE board_roles (name TEXT PRIMARY KEY, agent TEXT NOT NULL, session TEXT NOT NULL, set_at INTEGER NOT NULL);
INSERT INTO sessions (agent, id, name, active_at, last_seen) VALUES ('a', 's1', 'desk', ?1, ?1);
INSERT INTO board_roles VALUES ('lead', 'a', 's1', ?1);`, now.UnixMilli())
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"", "says"} {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := st.GetSession(t.Context(), "a", "s1")
		roles, rolesErr := st.Roles(t.Context())
		if err != nil || rolesErr != nil || s.Name != "desk" || s.About != want || len(roles) != 1 || roles[0].About != want {
			t.Errorf("session %+v, %v; roles %+v, %v; want %q", s, err, roles, rolesErr, want)
		}
		_, err = st.SetIntroduction(t.Context(), "a", "s1", "", "says")
		if err == nil {
			err = st.SetRole(t.Context(), bus.Role{Name: "lead", Agent: "a", Session: "s1", SetAt: now, About: "says"})
		}
		st.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}
