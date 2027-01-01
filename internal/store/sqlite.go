// Package store implements bus.Store on SQLite (pure Go, no cgo), so the
// binary cross-compiles to every platform Go supports.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"birdie/internal/bus"
)

const schema = `
CREATE TABLE IF NOT EXISTS agents (
	name       TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	delivery   TEXT NOT NULL DEFAULT 'pull',
	config     TEXT NOT NULL DEFAULT '{}',
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
	seq             INTEGER PRIMARY KEY AUTOINCREMENT,
	id              TEXT NOT NULL UNIQUE,
	thread_id       TEXT NOT NULL,
	in_reply_to     TEXT NOT NULL DEFAULT '',
	sender          TEXT NOT NULL,
	recipient       TEXT NOT NULL,
	content         TEXT NOT NULL,
	meta            TEXT NOT NULL DEFAULT '{}',
	status          TEXT NOT NULL,
	attempts        INTEGER NOT NULL DEFAULT 0,
	last_error      TEXT NOT NULL DEFAULT '',
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	delivered_at    INTEGER
);
CREATE INDEX IF NOT EXISTS messages_inbox ON messages(recipient, status, seq);
CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread_id, seq);
CREATE TABLE IF NOT EXISTS inbox_releases (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	recipient   TEXT NOT NULL,
	session     TEXT NOT NULL,
	digest      BOOLEAN NOT NULL,
	released_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS inbox_releases_session ON inbox_releases(recipient, session);
CREATE TABLE IF NOT EXISTS state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	agent     TEXT NOT NULL,
	id        TEXT NOT NULL,
	name      TEXT NOT NULL DEFAULT '',
	cwd       TEXT NOT NULL DEFAULT '',
	tier      TEXT NOT NULL DEFAULT 'pull',
	active_at INTEGER NOT NULL,
	last_seen INTEGER NOT NULL,
	PRIMARY KEY (agent, id)
);
-- Keep the decision texts and IDs after their messages expire or are deleted.
CREATE TABLE IF NOT EXISTS decisions (
	message_id     TEXT NOT NULL PRIMARY KEY,
	message_seq    INTEGER NOT NULL UNIQUE,
	thread_id      TEXT NOT NULL,
	sender         TEXT NOT NULL,
	from_session   TEXT NOT NULL,
	recipient      TEXT NOT NULL,
	asked_at       INTEGER NOT NULL,
	ask            TEXT NOT NULL,
	reply_options  TEXT NOT NULL,
	recommend      TEXT NOT NULL,
	target         TEXT NOT NULL,
	door           TEXT NOT NULL,
	undo           TEXT NOT NULL,
	wait           TEXT NOT NULL,
	confidence     TEXT NOT NULL,
	gaps           TEXT NOT NULL,
	form           TEXT NOT NULL,
	answered_at    INTEGER,
	reply_id       TEXT UNIQUE,
	verdict        TEXT NOT NULL DEFAULT '',
	verdict_parsed BOOLEAN NOT NULL DEFAULT 0,
	approved       TEXT NOT NULL DEFAULT '',
	not_approved   TEXT NOT NULL DEFAULT '',
	log_tag        TEXT NOT NULL DEFAULT '',
	superseded_by  TEXT,
	answer_direct  BOOLEAN NOT NULL DEFAULT 0,
	displaced_reply TEXT,
	request_text   TEXT NOT NULL,
	answer_text    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS decisions_open_thread
	ON decisions(thread_id, recipient, asked_at DESC, message_seq DESC) WHERE answered_at IS NULL;
CREATE VIRTUAL TABLE IF NOT EXISTS decisions_fts USING fts5(
	ask, recommend, target, undo, verdict, approved, not_approved, request_text, answer_text,
	content='decisions', content_rowid='message_seq'
);
CREATE TRIGGER IF NOT EXISTS decisions_fts_insert AFTER INSERT ON decisions BEGIN
	INSERT INTO decisions_fts(rowid, ask, recommend, target, undo, verdict, approved, not_approved, request_text, answer_text)
	VALUES (new.message_seq, new.ask, new.recommend, new.target, new.undo, new.verdict, new.approved, new.not_approved, new.request_text, new.answer_text);
END;
CREATE TRIGGER IF NOT EXISTS decisions_fts_update
AFTER UPDATE OF ask, recommend, target, undo, verdict, approved, not_approved, request_text, answer_text ON decisions BEGIN
	INSERT INTO decisions_fts(decisions_fts, rowid, ask, recommend, target, undo, verdict, approved, not_approved, request_text, answer_text)
	VALUES ('delete', old.message_seq, old.ask, old.recommend, old.target, old.undo, old.verdict, old.approved, old.not_approved, old.request_text, old.answer_text);
	INSERT INTO decisions_fts(rowid, ask, recommend, target, undo, verdict, approved, not_approved, request_text, answer_text)
	VALUES (new.message_seq, new.ask, new.recommend, new.target, new.undo, new.verdict, new.approved, new.not_approved, new.request_text, new.answer_text);
END;
CREATE TRIGGER IF NOT EXISTS decisions_fts_delete AFTER DELETE ON decisions BEGIN
	INSERT INTO decisions_fts(decisions_fts, rowid, ask, recommend, target, undo, verdict, approved, not_approved, request_text, answer_text)
	VALUES ('delete', old.message_seq, old.ask, old.recommend, old.target, old.undo, old.verdict, old.approved, old.not_approved, old.request_text, old.answer_text);
END;
`

// columns added to existing databases, oldest first.
var addedColumns = []struct{ table, column, def string }{
	{"messages", "from_session", "TEXT NOT NULL DEFAULT ''"},
	{"messages", "to_session", "TEXT NOT NULL DEFAULT ''"},
	{"messages", "lease_until", "INTEGER NOT NULL DEFAULT 0"},
	// taken_by is the session that took the message; error_at is when
	// last_error happened.
	{"messages", "taken_by", "TEXT NOT NULL DEFAULT ''"},
	{"messages", "error_at", "INTEGER NOT NULL DEFAULT 0"},
	{"sessions", "branch", "TEXT NOT NULL DEFAULT ''"},
	{"sessions", "state", "TEXT NOT NULL DEFAULT ''"},
	{"sessions", "ended_at", "INTEGER NOT NULL DEFAULT 0"},
	// held_at is when the sender was told the message is held for a session
	// that isn't running.
	{"messages", "held_at", "INTEGER NOT NULL DEFAULT 0"},
	// pull_only: the session gets messages only when it checks.
	{"sessions", "pull_only", "INTEGER NOT NULL DEFAULT 0"},
	{"messages", "priority", "INTEGER NOT NULL DEFAULT -1"},
	{"messages", "release_id", "INTEGER NOT NULL DEFAULT 0"},
	{"messages", "folded_into", "TEXT NOT NULL DEFAULT ''"},
	{"sessions", "hold_until", "INTEGER NOT NULL DEFAULT 0"},
	{"messages", "acked_at", "INTEGER NOT NULL DEFAULT 0"},
	{"messages", "ack_note", "TEXT NOT NULL DEFAULT ''"},
	{"messages", "deadline_shown", "INTEGER NOT NULL DEFAULT 0"},
	// A direct reply replaces an answer taken from the thread; the replaced reply answers nothing again.
	{"decisions", "answer_direct", "BOOLEAN NOT NULL DEFAULT 0"},
	{"decisions", "displaced_reply", "TEXT"},
	// unread_told is 1 once the sender knows that nobody takes the message, and
	// else 0. NULL means that an older birdie wrote it, which has no such notice.
	{"messages", "unread_told", "INTEGER"},
	// asked is the name a sender wrote that no session of recipient has.
	// after_seq is the last message there was when the letter was refused.
	{"refusals", "asked", "TEXT NOT NULL DEFAULT ''"},
	{"refusals", "after_seq", "INTEGER NOT NULL DEFAULT 0"},
	// times counts the refusals in the row. notice is the message that showed
	// it to a session.
	{"refusals", "times", "INTEGER NOT NULL DEFAULT 1"},
	{"refusals", "notice", "TEXT NOT NULL DEFAULT ''"},
	{"refusals", "urgent", "INTEGER NOT NULL DEFAULT 0"},
	// What a session says of itself. Its reports leave both alone.
	{"sessions", "given_name", "TEXT NOT NULL DEFAULT ''"},
	{"sessions", "about", "TEXT NOT NULL DEFAULT ''"},
	{"board_roles", "about", "TEXT NOT NULL DEFAULT ''"},
}

const (
	msgCols     = `m.id, m.thread_id, m.in_reply_to, m.sender, m.recipient, m.from_session, m.to_session, m.content, m.meta, m.status, m.attempts, m.created_at, m.priority`
	agentCols   = `a.name, a.token_hash, a.delivery, a.config, a.created_at`
	sessionCols = `agent, id, name, cwd, branch, tier, state, active_at, last_seen, ended_at, pull_only, hold_until, given_name, about`
	// trackCols follow msgCols for the delivery details birdie's own commands show.
	trackCols = `COALESCE(m.delivered_at, 0), m.taken_by, m.last_error, m.error_at, m.next_attempt_at`
	traceCols = `COALESCE(m.delivered_at, 0), m.taken_by, m.release_id > 0, m.folded_into != '', m.lease_until, m.acked_at, m.ack_note, m.deadline_shown`
)

type SQLite struct {
	db *sql.DB
	// A canceled claim can lose its DB connection while checking its window.
	settleMu sync.Mutex
	settling map[settleKey]settleWindow
}

var _ bus.Store = (*SQLite)(nil)

func Open(path string) (*SQLite, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// One connection serializes writers in-process; WAL plus busy_timeout
	// handles the CLI touching the same file concurrently.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if _, err := db.Exec(boardSchema + refusalSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := addColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	// Older databases gain the columns of these in addColumns.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS messages_sent ON messages(sender, from_session, seq);` + unreadIndexes + refusalIndex); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return &SQLite{db: db}, nil
}

func addColumns(db *sql.DB) error {
	for _, c := range addedColumns {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.def); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SQLite) Close() error {
	return s.db.Close()
}

type scanner interface{ Scan(...any) error }

func scanAgent(r scanner) (bus.Agent, error) {
	var a bus.Agent
	var cfg string
	var created int64
	if err := r.Scan(&a.Name, &a.TokenHash, &a.Delivery, &cfg, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return a, bus.ErrNotFound
		}
		return a, err
	}
	a.CreatedAt = time.UnixMilli(created).UTC()
	if err := json.Unmarshal([]byte(cfg), &a.Config); err != nil {
		return a, err
	}
	a.Description = a.Config["description"]
	a.Label = bus.LabelOf(a.Name, a.Config)
	return a, nil
}

func scanMessage(r scanner) (bus.Message, error) {
	var m bus.Message
	var meta string
	var created int64
	var priority int
	if err := r.Scan(&m.ID, &m.ThreadID, &m.InReplyTo, &m.From, &m.To, &m.FromSession, &m.ToSession, &m.Content, &meta, &m.Status, &m.Attempts, &created, &priority); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return m, bus.ErrNotFound
		}
		return m, err
	}
	m.CreatedAt = time.UnixMilli(created).UTC()
	m.Priority = priorityName(priority)
	if err := json.Unmarshal([]byte(meta), &m.Meta); err != nil {
		return m, err
	}
	if len(m.Meta) == 0 {
		m.Meta = nil
	}
	return m, nil
}

func priorityName(priority int) string {
	switch priority {
	case 0:
		return "p0"
	case 1:
		return "p1"
	case 3:
		return "p3"
	default:
		return ""
	}
}

func collectMessages(rows *sql.Rows, err error) ([]bus.Message, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	msgs := []bus.Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func (s *SQLite) CreateAgent(ctx context.Context, a bus.Agent) error {
	cfg, err := json.Marshal(a.Config)
	if err != nil {
		return err
	}
	if a.Config == nil {
		cfg = []byte("{}")
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO agents (name, token_hash, delivery, config, created_at) VALUES (?, ?, ?, ?, ?)`,
		a.Name, a.TokenHash, a.Delivery, string(cfg), a.CreatedAt.UnixMilli())
	return err
}

func (s *SQLite) DeleteAgent(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM agents WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return bus.ErrNotFound
	}
	return nil
}

func (s *SQLite) GetAgent(ctx context.Context, name string) (bus.Agent, error) {
	return scanAgent(s.db.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a WHERE a.name = ?`, name))
}

func (s *SQLite) AgentByTokenHash(ctx context.Context, hash string) (bus.Agent, error) {
	return scanAgent(s.db.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a WHERE a.token_hash = ?`, hash))
}

func (s *SQLite) ListAgents(ctx context.Context) ([]bus.Agent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+agentCols+` FROM agents a ORDER BY a.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := []bus.Agent{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func (s *SQLite) InsertMessage(ctx context.Context, m bus.Message) error {
	return insertMessage(ctx, s.db, m)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertMessage(ctx context.Context, db execer, m bus.Message) error {
	meta := []byte("{}")
	if len(m.Meta) > 0 {
		var err error
		if meta, err = json.Marshal(m.Meta); err != nil {
			return err
		}
	}
	var held int64 // the sender, told at send that the message is held, needs no notice
	if m.Held != "" {
		held = m.CreatedAt.UnixMilli()
	}
	priority := -1
	switch m.Priority {
	case "p0":
		priority = 0
	case "p1":
		priority = 1
	case "p3":
		priority = 3
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO messages (id, thread_id, in_reply_to, sender, recipient, from_session, to_session, content, meta, status, created_at, held_at, priority, unread_told)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		m.ID, m.ThreadID, m.InReplyTo, m.From, m.To, m.FromSession, m.ToSession, m.Content, string(meta), m.Status, m.CreatedAt.UnixMilli(), held, priority)
	return err
}

func (s *SQLite) GetMessage(ctx context.Context, id string) (bus.Message, error) {
	return scanMessage(s.db.QueryRowContext(ctx, `SELECT `+msgCols+` FROM messages m WHERE m.id = ?`, id))
}

func (s *SQLite) ThreadAccess(ctx context.Context, threadID, agent string) (bool, bool, error) {
	var total, mine int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(sender = ? OR recipient = ?), 0) FROM messages WHERE thread_id = ?`,
		agent, agent, threadID).Scan(&total, &mine)
	return total > 0, mine > 0, err
}

func (s *SQLite) Thread(ctx context.Context, threadID, agent string) ([]bus.Message, error) {
	return collectTraced(s.db.QueryContext(ctx,
		`SELECT `+msgCols+`, `+traceCols+` FROM messages m WHERE m.thread_id = ? AND (m.sender = ? OR m.recipient = ?) ORDER BY m.seq`,
		threadID, agent, agent))
}

func (s *SQLite) FirstMessageBetween(ctx context.Context, from, to, originalSenderSession, afterID string) (time.Time, error) {
	if bus.IsSystemSender(from) {
		return time.Time{}, nil
	}
	var first sql.NullInt64
	// Clock steps and equal timestamps cannot change send order.
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT created_at FROM messages INDEXED BY messages_sent
		WHERE sender = ? AND recipient = ? AND seq > (SELECT seq FROM messages WHERE id = ?)
		AND (sender != recipient OR ? = '' OR from_session != ?)
		ORDER BY seq LIMIT 1)`, from, to, afterID, originalSenderSession, originalSenderSession).Scan(&first)
	if err != nil || !first.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(first.Int64).UTC(), nil
}

func (s *SQLite) Sent(ctx context.Context, agent, session string, since time.Time, open bool, limit int) ([]bus.Message, error) {
	query := `SELECT ` + msgCols + `, ` + traceCols + ` FROM messages m WHERE m.sender = ? AND m.from_session = ? AND m.created_at >= ?`
	if open {
		query += ` AND m.status IN ('queued','claimed')`
	}
	return collectTraced(s.db.QueryContext(ctx, query+` ORDER BY m.seq DESC LIMIT ?`, agent, session, since.UnixMilli(), limit))
}

func collectTraced(rows *sql.Rows, err error) ([]bus.Message, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	msgs := []bus.Message{}
	for rows.Next() {
		scan := traceScanner{rows: rows}
		m, err := scanMessage(&scan)
		if err != nil {
			return nil, err
		}
		m.Trace = &scan.trace
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

type traceScanner struct {
	rows  *sql.Rows
	trace bus.Trace
}

func (s *traceScanner) Scan(dest ...any) error {
	var delivered, leaseUntil, acked int64
	err := s.rows.Scan(append(dest, &delivered, &s.trace.TakenBy, &s.trace.Released, &s.trace.Folded, &leaseUntil, &acked, &s.trace.AckNote, &s.trace.DeadlineShown)...)
	s.trace.DeliveredAt = unixMilli(delivered)
	s.trace.LeaseUntil = unixMilli(leaseUntil)
	s.trace.AckedAt = unixMilli(acked)
	return err
}

func (s *SQLite) HasNotice(ctx context.Context, threadID, agent, kind string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM messages WHERE thread_id = ? AND recipient = ?
		AND sender IN (?, ?) AND COALESCE(json_extract(meta, '$.notice'), '') = ?
	)`, threadID, agent, bus.SystemSender, bus.LegacySystemSender, kind).Scan(&exists)
	return exists, err
}

func (s *SQLite) ThreadSession(ctx context.Context, threadID, from, agent string) (string, error) {
	var id string
	// The pair comes first, as it always did: the session of agent that last
	// took part with from, or no session if they only exchanged messages
	// without one. Only when the two never exchanged a message here does a
	// follow-up go where agent last took part in the thread with anyone: the
	// session it sent from or took a message with, or no session if it did
	// so without one, so a reader that isn't a session can take it. A
	// session another sender merely addressed doesn't count there, since it
	// may never have seen the thread, and neither does a message given back
	// (a nack or expiry keeps taken_by). An agent following up to itself
	// gets no fallback, so a session can't hand mail back to itself. ?1 is
	// from, ?2 agent, ?3 the thread.
	const (
		pairSession = `((m.sender = ?1 AND m.recipient = ?2 AND ((m.taken_by != '' AND m.status != 'queued') OR m.to_session != ''))
		     OR (m.sender = ?2 AND m.recipient = ?1 AND m.from_session != ''))`
		pair = `((m.sender = ?1 AND m.recipient = ?2) OR (m.sender = ?2 AND m.recipient = ?1))`
		took = `m.status IN ('claimed', 'delivered', 'replied')`
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT CASE WHEN `+pairSession+` THEN
		          CASE WHEN m.sender = ?2 THEN m.from_session WHEN m.taken_by != '' AND m.status != 'queued' THEN m.taken_by ELSE m.to_session END
		        WHEN `+pair+` THEN ''
		        WHEN m.sender = ?2 AND m.from_session != '' THEN m.from_session
		        WHEN m.recipient = ?2 AND `+took+` THEN m.taken_by
		        ELSE '' END
		 FROM messages m WHERE m.thread_id = ?3
		   AND (`+pair+` OR (?1 != ?2 AND (m.sender = ?2 OR (m.recipient = ?2 AND `+took+`))))
		 ORDER BY CASE WHEN `+pairSession+` THEN 2 WHEN `+pair+` THEN 1 ELSE 0 END DESC, m.seq DESC LIMIT 1`,
		from, agent, threadID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// inboxWhere is the condition for messages a ClaimFilter may take. It uses the
// messages alias m.
func inboxWhere(f bus.ClaimFilter, now time.Time) (string, []any) {
	q := ` m.recipient = ? AND (m.status = 'queued' OR (m.status = 'claimed' AND m.lease_until > 0 AND m.lease_until <= ?))`
	args := []any{f.Agent, now.UnixMilli()}
	if f.RespectHold {
		q += ` AND (m.priority = 0 OR m.sender IN (?, ?, ?) OR NOT EXISTS
			(SELECT 1 FROM sessions WHERE agent = ? AND id = ? AND hold_until > ?))`
		args = append(args, "me", bus.SystemSender, bus.LegacySystemSender, f.Agent, f.Session, now.UnixMilli())
	}
	if f.Thread != "" {
		q += ` AND m.thread_id = ?`
		args = append(args, f.Thread)
	}
	if f.Session == "" {
		// A receiver that isn't a session takes what isn't for a running
		// one: never mail pinned to a session that is open.
		if f.Orphans {
			q += ` AND (m.to_session = '' OR m.to_session NOT IN
				(SELECT id FROM sessions WHERE agent = ? AND last_seen >= ? AND ended_at = 0))`
			args = append(args, f.Agent, f.LiveSince.UnixMilli())
		} else {
			q += ` AND m.to_session = ''`
		}
	} else {
		switch {
		case f.Unpinned && f.Orphans:
			// Mail for a session that has gone falls to this one too.
			q += ` AND (m.to_session = ? OR m.to_session = '' OR m.to_session NOT IN
				(SELECT id FROM sessions WHERE agent = ? AND last_seen >= ? AND ended_at = 0))`
			args = append(args, f.Session, f.Agent, f.LiveSince.UnixMilli())
		case f.Unpinned:
			q += ` AND (m.to_session = ? OR m.to_session = '')`
			args = append(args, f.Session)
		default:
			q += ` AND m.to_session = ?`
			args = append(args, f.Session)
		}
	}
	return q, args
}

// goesAlone is the condition for a letter that doesn't wait in a bundle which goes at goes.
func goesAlone(goes string) string {
	return fmt.Sprintf(` AND (m.taken_by != '' OR m.sender IN ('me', '%s', '%s')
		OR COALESCE(unixepoch(json_extract(m.meta, '$.proceed_at')) * 1000 < %s + %d, 0))`,
		bus.SystemSender, bus.LegacySystemSender, goes, bus.BundleDeadline.Milliseconds())
}

// heldBundle finds the bundle that a tagged chat's ordinary letters wait in: p1
// and unranked ones, but not those that go alone, which are the owner's,
// birdie's own, any with a deadline too near to wait, and any that was handed out
// before and came back: its host may still show it. due is when the bundle goes,
// zero without one. Until then pass is the condition for what goes alone, p3 too,
// since without a tag the bundle would have taken it along at once. It is due as
// soon as another tagged chat's p1 waits in it, or what waits is enough for one turn.
func heldBundle(ctx context.Context, q querier, f bus.ClaimFilter, where string, args []any, now time.Time) (pass string, due time.Time, err error) {
	if f.Bundle <= 0 || f.Thread != "" || f.At == bus.Midturn {
		return "", due, nil
	}
	own := fmt.Sprintf("m.created_at + %d", f.Bundle.Milliseconds())
	lead, leads := "0", []any{}
	for _, l := range f.Leads {
		lead += " OR (m.sender = ? AND m.from_session = ?)"
		leads = append(leads, l.Agent, l.Session)
	}
	var oldest sql.NullInt64
	var p0, fromLead bool
	var size int64
	err = q.QueryRowContext(ctx, `SELECT MIN(CASE WHEN m.priority IN (-1, 1) AND NOT (1`+goesAlone(own)+`) THEN m.created_at END),
		COALESCE(MAX(m.priority = 0), 0), COALESCE(MAX(m.priority = 1 AND (`+lead+`)), 0), COALESCE(SUM(length(m.content)), 0)
		FROM messages m WHERE`+where, append(leads, args...)...).Scan(&oldest, &p0, &fromLead, &size)
	if err != nil || !oldest.Valid {
		return "", due, err
	}
	if fromLead || size >= bus.BundleFull {
		return "", now, nil
	}
	due = time.UnixMilli(oldest.Int64).Add(f.Bundle)
	// A letter from the future means that the clock was set back: don't wait for it to catch up.
	if left := due.Sub(now); p0 || left <= 0 || left > f.Bundle+time.Minute {
		return "", due, nil
	}
	return goesAlone(fmt.Sprintf("MIN(%s, %d)", own, due.UnixMilli())), due, nil
}

// positionGate runs in the claim transaction so overlapping polls cannot
// both reserve the same digest window. The age checks use the same inbox
// predicate as the claim, including leases that have run out.
func positionGate(ctx context.Context, tx *sql.Tx, f bus.ClaimFilter, where string, args []any, now time.Time) (gate string, carry bool, err error) {
	held, midturn := "1, 3", " AND m.priority IN (-1, 0)"
	if f.Bundle > 0 && f.Thread == "" {
		// A tagged chat's unranked letters wait for the end of its turn as well, but not those that go alone.
		held, midturn = "-1, 1, 3", " AND (m.priority = 0 OR (m.priority = -1"+goesAlone(fmt.Sprintf("m.created_at + %d", f.Bundle.Milliseconds()))+"))"
	}
	var oldestHeld, oldestP3 sql.NullInt64
	var ready, p0 bool
	err = tx.QueryRowContext(ctx, `SELECT MIN(CASE WHEN m.priority IN (`+held+`) THEN m.created_at END),
		MIN(CASE WHEN m.priority = 3 THEN m.created_at END),
		COALESCE(MAX(m.priority IN (-1, 0, 1)), 0),
		COALESCE(MAX(m.priority = 0), 0) FROM messages m WHERE`+where, args...).Scan(&oldestHeld, &oldestP3, &ready, &p0)
	if err != nil {
		return "", false, err
	}

	// P0 brings held mail at either turn position. P3 that fits counts as
	// a digest release, including when it rides with a midturn P0.
	if p0 && f.Thread == "" {
		return "", true, nil
	}
	hold := " AND m.priority != 3"
	if f.At == bus.Boundary || f.At == bus.Turn {
		pass, due, err := heldBundle(ctx, tx, f, where, args, now)
		if err != nil {
			return "", false, err
		}
		if (ready && pass == "") || !oldestP3.Valid {
			return pass, pass == "" && !due.IsZero(), nil // a bundle goes whole
		}
		if pass != "" {
			hold = pass // unless a digest is due, which takes the bundle along
		}
	}
	// A turn host shouldn't keep overdue mail behind the digest clock or an idle cache.
	if f.At == bus.Turn && oldestP3.Int64 <= now.Add(-bus.HoldCeiling).UnixMilli() {
		return "", false, nil
	}
	if f.At == bus.Midturn && (!oldestHeld.Valid || oldestHeld.Int64 > now.Add(-bus.Valve).UnixMilli()) {
		return midturn, false, nil
	}

	var lastRelease, lastDigest int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(released_at), 0),
		COALESCE(MAX(CASE WHEN digest THEN released_at END), 0)
		FROM inbox_releases WHERE recipient = ? AND session = ?`, f.Agent, f.Session).Scan(&lastRelease, &lastDigest)
	if err != nil {
		return "", false, err
	}
	if f.At == bus.Midturn {
		if lastRelease == 0 || lastRelease <= now.Add(-bus.Valve).UnixMilli() {
			return "", false, nil
		}
		return midturn, false, nil
	}
	if f.At == bus.Turn {
		var activeAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT MAX(active_at) FROM sessions
			WHERE agent = ? AND id = ?`, f.Agent, f.Session).Scan(&activeAt)
		if err != nil {
			return "", false, err
		}
		warm := activeAt.Valid && activeAt.Int64 >= now.Add(-bus.CacheIdle).UnixMilli()
		ownerAge := now.Sub(f.OwnerAt)
		ownerWarm := f.Triage && !f.OwnerAt.IsZero() && ownerAge >= 0 && ownerAge <= bus.CacheIdle
		if !warm && !ownerWarm {
			// An idle host still gets held mail within IdleRelease, though it starts a cold turn.
			// Past it, the digest clock doesn't hold it either: what didn't fit the last digest goes too.
			if oldestP3.Int64 <= now.Add(-bus.IdleRelease).UnixMilli() {
				return "", false, nil
			}
			return hold, false, nil
		}
		cutoff := now.Add(-f.Digest).UnixMilli()
		if oldestP3.Int64 > cutoff || lastDigest > cutoff {
			return hold, false, nil
		}
		lastWarm := activeAt.Int64
		if ownerWarm && (!activeAt.Valid || f.OwnerAt.UnixMilli() > lastWarm) {
			lastWarm = f.OwnerAt.UnixMilli()
		}
		// The quiet hold never moves a digest across the cache-idle line.
		if f.Triage && (f.OwnerBusy || (ownerWarm && ownerAge < bus.QuietGap)) &&
			lastWarm > now.Add(-(bus.CacheIdle-bus.QuietGap)).UnixMilli() &&
			oldestP3.Int64 > now.Add(-bus.MaxDigest).UnixMilli() {
			return hold, false, nil
		}
		return "", false, nil
	}
	// Cache age can release fresh mail, but overflow still waits for the
	// next digest window or an immediate message it can ride with.
	cutoff := now.Add(-bus.DigestEvery).UnixMilli()
	if lastDigest == 0 || lastDigest <= cutoff {
		if oldestP3.Int64 <= cutoff {
			return "", false, nil
		}
		var idle bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions
			WHERE agent = ? AND id = ? AND active_at <= ?)`, f.Agent, f.Session, now.Add(-bus.CacheIdle).UnixMilli()).Scan(&idle)
		if err != nil || idle {
			return "", false, err
		}
	}
	return hold, false, nil
}

type settleKey struct{ agent, session, predicate string }

type settleWindow struct{ deadline, newest time.Time }

// settleDelay uses only fresh mail that passed the position gate. Holding the
// claim transaction keeps new arrivals from slipping into a settled batch.
func (s *SQLite) settleDelay(ctx context.Context, tx *sql.Tx, f bus.ClaimFilter, where string, args []any, now time.Time) (time.Duration, error) {
	cutoff := now.Add(-bus.CoalesceMax)
	var oldest, newest sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT MIN(m.created_at), MAX(m.created_at) FROM messages m WHERE`+where+
		` AND m.created_at > ?`, append(args, cutoff.UnixMilli())...).Scan(&oldest, &newest)
	if err != nil {
		return 0, err
	}
	s.settleMu.Lock()
	defer s.settleMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	for key, window := range s.settling {
		if window.deadline.Before(cutoff) {
			delete(s.settling, key)
		}
	}
	key := settleKey{f.Agent, f.Session, where}
	if !oldest.Valid {
		delete(s.settling, key)
		return 0, nil
	}
	oldestAt, newestAt := time.UnixMilli(oldest.Int64), time.UnixMilli(newest.Int64)
	maxWait := min(bus.CoalesceMax, oldestAt.Add(bus.CoalesceMax).Sub(now))
	// Keep the cap for an overlapping batch when its earliest rows age out
	// of the query. Without this, a steady stream can keep moving the cap.
	if window, ok := s.settling[key]; ok && !oldestAt.After(window.newest) {
		maxWait = min(maxWait, window.deadline.Sub(now))
	}
	delay := min(newestAt.Add(bus.Coalesce).Sub(now), maxWait)
	if delay <= 0 {
		delete(s.settling, key)
		return 0, nil
	}
	if s.settling == nil {
		s.settling = make(map[settleKey]settleWindow)
	}
	s.settling[key] = settleWindow{deadline: now.Add(maxWait), newest: newestAt}
	return delay, nil
}

func (s *SQLite) ClaimInbox(ctx context.Context, f bus.ClaimFilter, now time.Time) ([]bus.Message, time.Duration, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	var holdUntil int64
	if f.RespectHold {
		err := tx.QueryRowContext(ctx, `SELECT hold_until FROM sessions WHERE agent = ? AND id = ?`, f.Agent, f.Session).Scan(&holdUntil)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
	}
	wake := max(0, time.UnixMilli(holdUntil).Sub(now))
	release := holdUntil > 0 && wake == 0
	if release {
		// Consume the release with the claim, even when the inbox is empty.
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET hold_until = 0 WHERE agent = ? AND id = ?`, f.Agent, f.Session); err != nil {
			return nil, 0, err
		}
	}
	where, args := inboxWhere(f, now)
	all, order, cols := where, "m.seq", msgCols
	positioned := f.At != ""
	limit := f.Limit
	if positioned {
		gate, carry := "", release
		if !release {
			gate, carry, err = positionGate(ctx, tx, f, where, args, now)
			if err != nil {
				return nil, 0, err
			}
		}
		where += gate
		if !release && f.Thread == "" {
			delay, err := s.settleDelay(ctx, tx, f, where, args, now)
			if err != nil || delay > 0 {
				if wake > 0 && delay > 0 {
					delay = min(wake, delay)
				}
				return nil, delay, err
			}
		}
		if carry {
			// A carry can exceed the normal batch size, but even tiny
			// messages must leave the rest queued after 300 rows.
			limit = 300
		}
		order = "CASE m.priority WHEN 0 THEN 0 WHEN 3 THEN 2 ELSE 1 END, m.seq"
		if f.Triage {
			order = `CASE WHEN m.priority = 0 THEN 0 WHEN m.priority != 3 THEN 1
				WHEN json_extract(m.meta, '$.kind') = 'status'
				 AND json_extract(m.meta, '$.state') IN ('blocked', 'failing') THEN 2
				ELSE 3 END, m.seq`
		}
		cols = strings.Replace(msgCols, "m.content", digestContent, 1)
	}
	// Sizes first, so only what fits in one batch is read.
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.priority, `+contentSize+`, (m.status != 'queued' OR m.taken_by != '')
		FROM messages m WHERE`+where+` ORDER BY `+order+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, 0, err
	}
	var ids []any
	pointers := make(map[string]int)
	reclaimed := make(map[string]bool)
	total, digest := 0, 0
	for rows.Next() {
		var id string
		var priority, size int
		var wasClaimed bool
		if err := rows.Scan(&id, &priority, &size, &wasClaimed); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if positioned && priority == 3 {
			if size > bus.MaxDigestBytes {
				// An individually oversized message is shown as a pointer so
				// it can leave the queue and the full text stays in its thread.
				pointers[id], size = size, 0
			}
			if digest+size > bus.MaxDigestBytes {
				break
			}
			digest += size
		}
		if len(ids) > 0 && total+size > bus.MaxBatchBytes {
			break
		}
		ids, total = append(ids, id), total+size
		if positioned && f.Triage && wasClaimed {
			reclaimed[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(ids) == 0 {
		_, due, err := heldBundle(ctx, tx, f, all, args, now)
		if err != nil {
			return nil, 0, err
		}
		if left := due.Sub(now); left > 0 && (wake == 0 || left < wake) {
			wake = left // nothing else tells a waiting claim that the bundle is due
		}
		return []bus.Message{}, wake, tx.Commit()
	}
	if positioned && f.Triage {
		order = "m.seq" // Triage needs the original sequence for trails and newest leads.
	}
	msgs, err := collectMessages(tx.QueryContext(ctx,
		`SELECT `+cols+` FROM messages m WHERE m.id IN (?`+strings.Repeat(", ?", len(ids)-1)+`) ORDER BY `+order, ids...))
	if err != nil {
		return nil, 0, err
	}
	var delivered any
	for i := range msgs {
		m := &msgs[i]
		m.ContentBytes = pointers[m.ID]
		m.Status = bus.StatusClaimed
		if f.LeaseUntil.IsZero() {
			m.Status, delivered = bus.StatusDelivered, now.UnixMilli()
		} else {
			m.LeaseUntil = f.LeaseUntil.UnixMilli()
		}
	}
	out := msgs
	var folded map[string]string
	if positioned && f.Triage {
		out, folded = bus.TriageClaim(msgs, reclaimed)
	}
	reserved := false
	for _, m := range msgs {
		var releaseID int64
		if ((positioned || release) && m.Priority == "p3") || (f.At == bus.Midturn && m.Priority == "p1") {
			// Keep earlier reservations even when an expired member rides
			// with another claim. Returning that claim cancels only its own.
			result, err := tx.ExecContext(ctx, `INSERT INTO inbox_releases (recipient, session, digest, released_at)
				VALUES (?, ?, ?, ?)`, f.Agent, f.Session, m.Priority == "p3", now.UnixMilli())
			if err != nil {
				return nil, 0, err
			}
			releaseID, err = result.LastInsertId()
			if err != nil {
				return nil, 0, err
			}
			reserved = true
		}
		_, err = tx.ExecContext(ctx, `UPDATE messages SET status = ?, delivered_at = ?, lease_until = ?, taken_by = ?,
			release_id = ?, folded_into = ?, deadline_shown = ? WHERE id = ?`, m.Status, delivered, m.LeaseUntil, f.Session, releaseID, folded[m.ID], f.DeadlineShown, m.ID)
		if err != nil {
			return nil, 0, err
		}
	}
	if reserved {
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_releases WHERE released_at <= ?`, now.Add(-max(bus.Valve, bus.MaxDigest)).UnixMilli()); err != nil {
			return nil, 0, err
		}
	}
	return out, 0, tx.Commit()
}

const contentSize = `length(CAST(m.content AS BLOB))`

// spaceChars is SQL for every character unicode.IsSpace accepts, as strings.TrimSpace trims them.
const spaceChars = `char(9, 10, 11, 12, 13, 32, 133, 160, 5760, 8192, 8193, 8194, 8195, 8196, 8197, 8198, 8199, 8200, 8201, 8202, 8232, 8233, 8239, 8287, 12288)`

// digestContent replaces an oversized p3 body with a pointer. A question keeps its marker in front, so triage
// and the renderers still treat it as a question (bus.AsksQuestions).
var digestContent = fmt.Sprintf(`CASE WHEN m.priority = 3 AND %[1]s > %[2]d
	THEN CASE WHEN substr(lower(ltrim(substr(m.content, 1, 65536), %[5]s)), 1, %[3]d) = '%[4]s'
		THEN '%[4]s ' ELSE '' END || printf('(%%d bytes; read it in the thread)', %[1]s)
	ELSE m.content END`, contentSize, bus.MaxDigestBytes, len(bus.ClarifyMarker), bus.ClarifyMarker, spaceChars)

// waiting is the condition for a message still waiting to be taken: queued,
// or claimed with the lease run out.
const waiting = `(m.status = 'queued' OR (m.status = 'claimed' AND m.lease_until > 0 AND m.lease_until <= ?))`

// pressing is bus.HeldMessage.Pressing, read without the rest of the metadata.
const pressing = `(m.priority IN (0, 1) OR COALESCE(json_extract(m.meta, '$.kind') IN ('question', 'decision'), 0)
	OR COALESCE(json_extract(m.meta, '$.proceed_at'), '') != '')`

const pinnedHeldSince = `MAX(m.created_at, COALESCE(CASE WHEN s.ended_at > 0 THEN s.ended_at ELSE s.last_seen END, 0))`

func (s *SQLite) SettleHeld(ctx context.Context, q bus.HoldQuery, build func([]bus.HeldMessage) []bus.Message) ([]bus.HeldMessage, []bus.Message, error) {
	where := `m.sender NOT IN (?, ?) AND ` + waiting + `
		AND m.recipient IN (SELECT name FROM agents WHERE delivery = 'pull')`
	args := []any{bus.SystemSender, bus.LegacySystemSender, q.Now.UnixMilli()}
	session := `m.to_session != '' AND s.ended_at > 0`
	if q.Lapsed {
		session = `m.to_session != '' AND (s.id IS NULL OR s.ended_at > 0 OR s.last_seen < ?)`
		args = append(args, q.LiveSince.UnixMilli())
		if len(q.Unrouted) > 0 {
			// Before sessions were required, a new conversation could be
			// queued for the agent alone, and no session takes it now. Mail
			// in a thread the recipient spoke in, or took a message in
			// without a session, is left alone: it knows that thread, and
			// whoever waits on it or reads without a session takes it (see
			// Bus.Send). A take by a session doesn't count: that session was
			// handed the message, and nothing says it waits on the thread. The
			// route is checked again here, in the same transaction, so a
			// default chosen or fallback turned on since Unrouted was made
			// keeps the mail for the session that can now take it.
			session = `(` + session + `) OR (m.to_session = '' AND m.recipient IN (?` + strings.Repeat(", ?", len(q.Unrouted)-1) + `)
				AND NOT EXISTS (SELECT 1 FROM messages p WHERE p.thread_id = m.thread_id AND p.seq < m.seq
					AND (p.sender = m.recipient OR (p.recipient = m.recipient AND p.status IN ('claimed', 'delivered', 'replied') AND p.taken_by = '')))
				AND NOT EXISTS (SELECT 1 FROM agents a LEFT JOIN sessions d ON d.agent = a.name AND d.ended_at = 0
					AND d.last_seen >= ? AND d.name = json_extract(a.config, '$.default_session')
					WHERE a.name = m.recipient AND (json_extract(a.config, '$.fallback') = 'on' OR d.id IS NOT NULL))
				AND m.created_at < ?)`
			for _, agent := range q.Unrouted {
				args = append(args, agent)
			}
			before := int64(math.MaxInt64)
			if !q.UnpinnedBefore.IsZero() {
				before = q.UnpinnedBefore.UnixMilli()
			}
			args = append(args, q.LiveSince.UnixMilli(), before)
		}
	}
	where += ` AND (` + session + `)`
	if q.Expire {
		// Mail for no session counts from when its sender was told it is
		// held, so it never expires untold, and an upgrade leaves time to
		// choose a default before mail sent long ago expires.
		where += ` AND CASE WHEN m.to_session = '' THEN m.held_at > 0 AND m.held_at < ?
			ELSE ` + pinnedHeldSince + ` < ? END`
		args = append(args, q.Before.UnixMilli(), q.Before.UnixMilli())
	} else {
		where += ` AND m.held_at = 0`
		if !q.StoppedBefore.IsZero() {
			// A stop in the future means that the clock was set back since.
			where += ` AND (m.to_session = '' OR s.id IS NULL OR m.priority = 0 OR COALESCE(json_extract(m.meta, '$.proceed_at'), '') != ''
				OR CASE WHEN s.ended_at > 0 THEN s.ended_at ELSE s.last_seen END NOT BETWEEN ? AND ?)`
			args = append(args, q.StoppedBefore.UnixMilli()+1, q.Now.Add(time.Minute).UnixMilli())
		}
	}
	args = append(args, q.Limit)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	// A byte prefix covers every preview rune without stopping at embedded NULs.
	// Notices need routing details, not full content or caller-supplied metadata.
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.thread_id, m.in_reply_to, m.sender, m.recipient,
		m.from_session, m.to_session, substr(CAST(m.content AS BLOB), 1, ?), '{}',
		m.status, m.attempts, m.created_at, m.priority, COALESCE(s.name, ''), COALESCE(CASE WHEN s.ended_at > 0 THEN s.ended_at ELSE s.last_seen END, 0), `+pressing+` FROM messages m
		LEFT JOIN sessions s ON s.agent = m.recipient AND s.id = m.to_session
		WHERE `+where+` ORDER BY m.seq LIMIT ?`, append([]any{4 * bus.PreviewRunes}, args...)...)
	if err != nil {
		return nil, nil, err
	}
	var held []bus.HeldMessage
	for rows.Next() {
		var h bus.HeldMessage
		var stopped int64
		m, err := scanMessage(withMore{rows, []any{&h.SessionName, &stopped, &h.Pressing}})
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		h.Message = m
		h.StoppedAt = unixMilli(stopped)
		held = append(held, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(held) == 0 {
		return nil, nil, err
	}
	for i := range held {
		var err error
		if q.Expire {
			_, err = tx.ExecContext(ctx, `UPDATE messages SET status = 'expired', lease_until = 0 WHERE id = ?`, held[i].ID)
			held[i].Status = bus.StatusExpired
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE messages SET held_at = ? WHERE id = ?`, q.Now.UnixMilli(), held[i].ID)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	notices := build(held)
	for _, n := range notices {
		if err := insertMessage(ctx, tx, n); err != nil {
			return nil, nil, err
		}
	}
	return held, notices, tx.Commit()
}

// withMore scans msgCols followed by more columns into more.
type withMore struct {
	r    scanner
	more []any
}

func (w withMore) Scan(dest ...any) error { return w.r.Scan(append(dest, w.more...)...) }

func (s *SQLite) InboxAllowsHeld(ctx context.Context, f bus.ClaimFilter, id string, now time.Time) (open bool, bundled time.Time, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, bundled, err
	}
	defer tx.Rollback()
	where, args := inboxWhere(f, now)
	gate, _, err := positionGate(ctx, tx, f, where, args, now)
	if err != nil || gate == "" || f.Bundle == 0 {
		return gate == "" && err == nil, bundled, err
	}
	_, due, err := heldBundle(ctx, tx, f, where, args, now)
	if err != nil {
		return false, bundled, err
	}
	var alone bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE`+where+gate+` AND m.id = ?)`, append(args, id)...).Scan(&alone)
	if !alone {
		bundled = due
	}
	return alone, bundled, err
}

func (s *SQLite) CountInbox(ctx context.Context, f bus.ClaimFilter, now time.Time) (bus.InboxCounts, error) {
	where, args := inboxWhere(f, now)
	var counts bus.InboxCounts
	pass, _, err := heldBundle(ctx, s.db, f, where, args, now)
	if err != nil {
		return counts, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN m.priority IN (-1, 0, 1)`+pass+` THEN 1 END),
		COALESCE(MAX(CASE WHEN m.priority = 0 THEN m.created_at END), 0)
		FROM messages m WHERE`+where, args...).Scan(&counts.Unread, &counts.Urgent, &counts.NewestP0)
	return counts, err
}

func (s *SQLite) CountSent(ctx context.Context, from, to, fromSession, toSession string, since time.Time) (int, error) {
	q := `SELECT COUNT(*) FROM messages WHERE sender = ? AND recipient = ? AND from_session = ? AND created_at >= ?`
	args := []any{from, to, fromSession, since.UnixMilli()}
	if toSession != "" {
		q += ` AND to_session = ?`
		args = append(args, toSession)
	}
	var n int
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

func (s *SQLite) DueOutbound(ctx context.Context, now time.Time, limit int) ([]bus.Outbound, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+msgCols+`, `+agentCols+` FROM messages m JOIN agents a ON a.name = m.recipient
		 WHERE m.status = 'queued' AND a.delivery != 'pull' AND m.next_attempt_at <= ?
		 ORDER BY m.seq LIMIT ?`, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bus.Outbound
	for rows.Next() {
		var o bus.Outbound
		var meta, cfg string
		var mCreated, aCreated int64
		var priority int
		m, a := &o.Message, &o.Agent
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.InReplyTo, &m.From, &m.To, &m.FromSession, &m.ToSession, &m.Content, &meta, &m.Status, &m.Attempts, &mCreated, &priority,
			&a.Name, &a.TokenHash, &a.Delivery, &cfg, &aCreated); err != nil {
			return nil, err
		}
		m.CreatedAt, a.CreatedAt = time.UnixMilli(mCreated).UTC(), time.UnixMilli(aCreated).UTC()
		m.Priority = priorityName(priority)
		if err := json.Unmarshal([]byte(meta), &m.Meta); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(cfg), &a.Config); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *SQLite) MarkDelivered(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE messages SET status = 'delivered', delivered_at = ?, last_error = '' WHERE id = ?`, at.UnixMilli(), id)
	return err
}

func (s *SQLite) MarkClaimed(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE messages SET status = 'claimed', lease_until = 0, last_error = '' WHERE id = ?`, id)
	return err
}

// Capture the lead's lease before the update changes it. Only members of that
// claim can follow it, including when a legacy caller does not supply a lease.
const settleLead = `WITH claim AS MATERIALIZED (SELECT lease_until FROM messages
	WHERE id = ?1 AND recipient = ?2 AND status = 'claimed' AND (?3 = 0 OR lease_until = ?3)) `

const settleMembers = ` WHERE recipient = ?2 AND status = 'claimed'
	AND (id = ?1 OR folded_into = ?1) AND lease_until = (SELECT lease_until FROM claim)`

func (s *SQLite) Settle(ctx context.Context, id, agent string, ok bool, at time.Time, leaseUntil int64) ([]string, error) {
	if !ok {
		return s.returnClaim(ctx, id, agent, leaseUntil)
	}
	return settledIDs(s.db.QueryContext(ctx, settleLead+`UPDATE messages SET status = 'delivered', delivered_at = ?4, lease_until = 0`+
		settleMembers+` RETURNING id`, id, agent, leaseUntil, at.UnixMilli()))
}

// unanswered holds for m if nothing came back on its thread after it, other
// than an answer to something earlier.
const unanswered = `NOT EXISTS (
	SELECT 1 FROM messages r WHERE r.thread_id = m.thread_id AND r.sender = m.recipient AND r.recipient = m.sender AND r.seq > m.seq
		AND (m.sender != m.recipient OR r.from_session != m.from_session)
		AND COALESCE((SELECT p.seq FROM messages p WHERE p.id = r.in_reply_to), m.seq) >= m.seq)`

func (s *SQLite) SettleTelling(ctx context.Context, id, agent string, at time.Time, leaseUntil int64, consent bool, build func([]bus.Message) []bus.Message) ([]string, []bus.Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	// No turn could answer, so silence on a deadline in it isn't consent, whether or not a notice says so.
	ids, err := settledIDs(tx.QueryContext(ctx, settleLead+`UPDATE messages SET status = 'delivered', delivered_at = ?4, lease_until = 0, deadline_shown = deadline_shown AND ?5`+
		settleMembers+` RETURNING id`, id, agent, leaseUntil, at.UnixMilli(), consent))
	if err != nil || len(ids) == 0 {
		return nil, nil, err
	}
	settled := make([]bus.Message, 0, len(ids))
	for _, id := range ids {
		m, err := scanMessage(tx.QueryRowContext(ctx, `SELECT `+msgCols+` FROM messages m WHERE m.id = ? AND `+unanswered, id))
		if errors.Is(err, bus.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		settled = append(settled, m)
	}
	notices := build(settled)
	for _, n := range notices {
		if err := insertMessage(ctx, tx, n); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return ids, notices, nil
}

func (s *SQLite) Renew(ctx context.Context, id, agent string, current, now, until int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE messages SET lease_until = ?5
		WHERE recipient = ?2 AND status = 'claimed' AND (id = ?1 OR folded_into = ?1)
		  AND lease_until = ?3 AND lease_until > ?4 AND lease_until < ?5`, id, agent, current, now, until)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func settledIDs(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *SQLite) returnClaim(ctx context.Context, id, agent string, leaseUntil int64) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, settleLead+`DELETE FROM inbox_releases WHERE id IN (SELECT release_id FROM messages`+
		settleMembers+`)`, id, agent, leaseUntil); err != nil {
		return nil, err
	}
	ids, err := settledIDs(tx.QueryContext(ctx, settleLead+`UPDATE messages SET status = 'queued', lease_until = 0, folded_into = '', deadline_shown = 0`+
		settleMembers+` RETURNING id`, id, agent, leaseUntil))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *SQLite) MarkAcked(ctx context.Context, id, agent, session, note string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var sender, recipient, status, taker, toSession, fromSession string
	var ackedAt int64
	err = tx.QueryRowContext(ctx, `SELECT sender, recipient, status, taken_by, to_session, from_session, acked_at
		FROM messages WHERE id = ?`, id).Scan(&sender, &recipient, &status, &taker, &toSession, &fromSession, &ackedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return bus.ErrNotFound
	}
	if err != nil {
		return err
	}
	if recipient != agent {
		return bus.ErrNotFound
	}
	received := session == taker
	if taker == "" {
		// A sessionless reader leaves no taker on the message.
		received = session == toSession || session == ""
	}
	if !received || (sender == recipient && (session == "" || session == fromSession)) {
		return fmt.Errorf("%w: only the session that received this message can acknowledge it", bus.ErrForbidden)
	}
	// A claim can still be returned and delivered to a different session.
	switch status {
	case bus.StatusDelivered, bus.StatusReplied:
	default:
		return fmt.Errorf("%w: this message hasn't been shown to you yet", bus.ErrForbidden)
	}
	if ackedAt != 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET acked_at = ?, ack_note = ? WHERE id = ? AND acked_at = 0`,
		at.UnixMilli(), note, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) MarkReplied(ctx context.Context, id, agent, session string, sameAgent bool) (bool, error) {
	// A reply can beat the lead's ack. Deliver the rest of that claim before
	// losing the lead's lease, but mark only the message answered as replied.
	res, err := s.db.ExecContext(ctx, `WITH parent AS MATERIALIZED (SELECT id, status, lease_until FROM messages
		WHERE id = ?2 AND recipient = ?3 AND status != 'failed'
		  AND (status != 'replied' OR lease_until != 0 OR delivered_at IS NULL)
		  AND (status IN ('delivered', 'replied', 'expired')
		       OR (?5 = '' AND NOT ?4)
		       OR (?5 != '' AND (
		           (status = 'claimed' AND taken_by = ?5)
		           OR (status = 'queued' AND (to_session = ?5 OR (to_session = '' AND NOT ?4)))))))
		UPDATE messages SET status = CASE id WHEN ?2 THEN 'replied' ELSE 'delivered' END,
			lease_until = 0, delivered_at = COALESCE(delivered_at, ?1)
		WHERE id IN (SELECT id FROM parent UNION ALL SELECT id FROM messages
			WHERE recipient = ?3 AND folded_into = ?2 AND status = 'claimed'
				AND lease_until = (SELECT lease_until FROM parent WHERE status = 'claimed'))`,
		time.Now().UnixMilli(), id, agent, sameAgent, session)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *SQLite) ReleaseOutbound(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE messages SET status = 'queued', next_attempt_at = 0 WHERE status = 'claimed'
		AND recipient IN (SELECT name FROM agents WHERE delivery != 'pull')`)
	return err
}

func (s *SQLite) UpsertSession(ctx context.Context, ses bus.Session) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE last_seen < ?`, ses.LastSeen.Add(-bus.SessionKeep).UnixMilli()); err != nil {
			return err
		}
		known := true
		if ses.Follows != "" {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE agent = ? AND id = ?)`, ses.Agent, ses.ID).Scan(&known); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions (agent, id, name, cwd, branch, tier, state, active_at, last_seen) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(agent, id) DO UPDATE SET name = excluded.name, cwd = excluded.cwd, branch = excluded.branch, tier = excluded.tier,
				state = excluded.state, active_at = MAX(active_at, excluded.active_at), last_seen = excluded.last_seen, ended_at = 0`,
			ses.Agent, ses.ID, ses.Name, ses.Cwd, ses.Branch, ses.Tier, ses.State, ses.ActiveAt.UnixMilli(), ses.LastSeen.UnixMilli())
		if err != nil || known {
			return err
		}
		return moveIntroduction(ctx, tx, ses.Agent, ses.Follows, ses.ID)
	})
}

// moveIntroduction gives what agent's session from says of itself to the
// session to, unless that one says something already.
func moveIntroduction(ctx context.Context, tx *sql.Tx, agent, from, to string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sessions AS dst SET given_name = src.given_name, about = src.about
		FROM sessions AS src WHERE dst.agent = ? AND dst.id = ? AND dst.about = '' AND src.agent = dst.agent AND src.id = ?`, agent, to, from); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET given_name = '', about = '' WHERE agent = ? AND id = ?`, agent, from)
	return err
}

func (s *SQLite) EndSession(ctx context.Context, agent, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET ended_at = ? WHERE agent = ? AND id = ?`, at.UnixMilli(), agent, id)
	return err
}

func (s *SQLite) GetSession(ctx context.Context, agent, id string) (bus.Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE agent = ? AND id = ?`, agent, id))
}

func (s *SQLite) SetSessionHold(ctx context.Context, agent, id string, until time.Time, clear bool) (bus.Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `UPDATE sessions
		SET hold_until = CASE WHEN ? AND hold_until <= 0 THEN hold_until ELSE ? END
		WHERE agent = ? AND id = ? RETURNING `+sessionCols, clear, until.UnixMilli(), agent, id))
}

func (s *SQLite) SetIntroduction(ctx context.Context, agent, id, name, about string) (bus.Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `UPDATE sessions SET given_name = ?, about = ? WHERE agent = ? AND id = ? RETURNING `+sessionCols,
		name, about, agent, id))
}

func (s *SQLite) MoveSession(ctx context.Context, agent, from, to string, liveSince time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !liveSince.IsZero() {
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE agent = ? AND id = ? AND last_seen >= ? AND ended_at = 0)`,
			agent, to, liveSince.UnixMilli()).Scan(&live); err != nil {
			return err
		} else if !live {
			return bus.ErrNotFound
		}
	}
	for _, q := range []string{
		`UPDATE messages SET to_session = ? WHERE recipient = ? AND to_session = ?`,
		`UPDATE messages SET taken_by = ? WHERE recipient = ? AND taken_by = ?`,
		`UPDATE inbox_releases SET session = ? WHERE recipient = ? AND session = ?`,
		`UPDATE messages SET from_session = ? WHERE sender = ? AND from_session = ?`,
		`UPDATE refusals SET to_session = ? WHERE recipient = ? AND to_session = ?`,
		`UPDATE refusals SET from_session = ? WHERE sender = ? AND from_session = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, to, agent, from); err != nil {
			return err
		}
	}
	// The stand-in and the real session are the same conversation.
	if _, err := tx.ExecContext(ctx, `UPDATE sessions AS dst
		SET pull_only = MAX(dst.pull_only, src.pull_only), hold_until = MAX(dst.hold_until, src.hold_until)
		FROM sessions AS src WHERE dst.agent = ? AND dst.id = ? AND src.agent = dst.agent AND src.id = ?`, agent, to, from); err != nil {
		return err
	}
	// What a subagent said of itself isn't the main chat's (liveSince is set then).
	if liveSince.IsZero() {
		if err := moveIntroduction(ctx, tx, agent, from, to); err != nil {
			return err
		}
	}
	// The hold moved with it; left on the stand-in, a later move could bring back a hold already cleared.
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET hold_until = 0 WHERE agent = ? AND id = ?`, agent, from); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) SetSessionPullOnly(ctx context.Context, agent, id string, on bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET pull_only = ? WHERE agent = ? AND id = ?`, on, agent, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: session %s of %s", bus.ErrNotFound, id, agent)
	}
	return nil
}

func (s *SQLite) SessionPullOnly(ctx context.Context, agent, id string) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, `SELECT pull_only FROM sessions WHERE agent = ? AND id = ?`, agent, id).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return on, err
}

func (s *SQLite) LastSeenBefore(ctx context.Context, t time.Time) (time.Time, error) {
	var ms int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(last_seen), 0) FROM sessions WHERE last_seen < ?`, t.UnixMilli()).Scan(&ms)
	return unixMilli(ms), err
}

func (s *SQLite) LiveSessions(ctx context.Context, agent string, since time.Time) ([]bus.Session, error) {
	return collectSessions(s.db.QueryContext(ctx, `SELECT `+sessionCols+` FROM sessions
		WHERE agent = ? AND last_seen >= ? AND ended_at = 0 ORDER BY active_at DESC, id`, agent, since.UnixMilli()))
}

func (s *SQLite) RecentSessions(ctx context.Context, agent string, since time.Time) ([]bus.Session, error) {
	return collectSessions(s.db.QueryContext(ctx, `SELECT `+sessionCols+` FROM sessions
		WHERE agent = ? AND last_seen >= ? ORDER BY active_at DESC, id`, agent, since.UnixMilli()))
}

func (s *SQLite) QueuedBySession(ctx context.Context, now, holdSince time.Time) (map[[2]string]int, error) {
	// Start with agents and constrain status so the inbox index skips settled mail.
	rows, err := s.db.QueryContext(ctx, `SELECT m.recipient, m.to_session, COUNT(*)
		FROM agents a CROSS JOIN messages m ON m.recipient = a.name
		LEFT JOIN sessions s ON s.agent = m.recipient AND s.id = m.to_session
		WHERE a.delivery = 'pull' AND m.status IN ('queued', 'claimed') AND `+waiting+`
		AND (s.id IS NULL OR (s.ended_at = 0 AND s.last_seen >= ?) OR `+pinnedHeldSince+` >= ?)
		GROUP BY m.recipient, m.to_session`, now.UnixMilli(), now.Add(-bus.SessionTTL).UnixMilli(), holdSince.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[[2]string]int)
	for rows.Next() {
		var key [2]string
		var count int
		if err := rows.Scan(&key[0], &key[1], &count); err != nil {
			return nil, err
		}
		counts[key] = count
	}
	return counts, rows.Err()
}

func collectSessions(rows *sql.Rows, err error) ([]bus.Session, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bus.Session
	for rows.Next() {
		ses, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ses)
	}
	return out, rows.Err()
}

func scanSession(r scanner) (bus.Session, error) {
	var ses bus.Session
	var active, seen, ended, hold int64
	err := r.Scan(&ses.Agent, &ses.ID, &ses.Name, &ses.Cwd, &ses.Branch, &ses.Tier, &ses.State, &active, &seen, &ended, &ses.PullOnly, &hold, &ses.GivenName, &ses.About)
	if errors.Is(err, sql.ErrNoRows) {
		return ses, bus.ErrNotFound
	}
	if ses.PullOnly {
		ses.Tier = bus.TierPull
	}
	ses.ActiveAt, ses.LastSeen = time.UnixMilli(active).UTC(), time.UnixMilli(seen).UTC()
	ses.EndedAt, ses.HoldUntil = unixMilli(ended), unixMilli(hold)
	return ses, err
}

// unixMilli reads a time stored as milliseconds, where 0 means none.
func unixMilli(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func (s *SQLite) RecordFailure(ctx context.Context, id, errMsg string, next time.Time, failed bool) error {
	status := bus.StatusQueued
	if failed {
		status = bus.StatusFailed
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE messages SET attempts = attempts + 1, last_error = ?, error_at = ?, next_attempt_at = ?, status = ? WHERE id = ?`,
		errMsg, time.Now().UnixMilli(), next.UnixMilli(), status, id)
	return err
}

// Delivery sums up how messages to one agent are getting through.
type Delivery struct {
	// Waiting counts messages the agent hasn't got yet. Oldest is when the
	// oldest of them was sent.
	Waiting int
	Oldest  time.Time
	// Delivered is when a message last reached the agent.
	Delivered time.Time
	// Error is why the latest try failed, at ErrorAt, when no message has got
	// through since. ErrorID is the message tried. Retry is when the next try
	// is due; it is zero when birdie gave up on that message.
	Error   string
	ErrorID string
	ErrorAt time.Time
	Retry   time.Time
	// GaveUp counts messages birdie stopped trying to deliver since the time
	// asked about.
	GaveUp int
}

// Deliveries sums up delivery to each agent that has been sent a message,
// counting messages given up on since a time.
func (s *SQLite) Deliveries(ctx context.Context, since time.Time) (map[string]Delivery, error) {
	out, err := s.deliveryCounts(ctx, since)
	if err != nil {
		return nil, err
	}
	return out, s.addFailures(ctx, out)
}

func (s *SQLite) deliveryCounts(ctx context.Context, since time.Time) (map[string]Delivery, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT recipient,
			COALESCE(SUM(status IN ('queued', 'claimed')), 0),
			COALESCE(MIN(CASE WHEN status IN ('queued', 'claimed') THEN created_at END), 0),
			COALESCE(MAX(delivered_at), 0),
			COALESCE(SUM(status = 'failed' AND error_at >= ?), 0)
		FROM messages GROUP BY recipient`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Delivery{}
	for rows.Next() {
		var name string
		var d Delivery
		var oldest, delivered int64
		if err := rows.Scan(&name, &d.Waiting, &oldest, &delivered, &d.GaveUp); err != nil {
			return nil, err
		}
		d.Oldest, d.Delivered = unixMilli(oldest), unixMilli(delivered)
		out[name] = d
	}
	return out, rows.Err()
}

// addFailures records each agent's latest failure, if nothing got through
// after it.
func (s *SQLite) addFailures(ctx context.Context, out map[string]Delivery) error {
	rows, err := s.db.QueryContext(ctx, `SELECT recipient, id, last_error, error_at, status, next_attempt_at FROM messages
		WHERE last_error != '' AND error_at > 0 AND status IN ('queued', 'failed') ORDER BY error_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, id, msg, status string
		var at, next int64
		if err := rows.Scan(&name, &id, &msg, &at, &status, &next); err != nil {
			return err
		}
		d := out[name]
		if t := unixMilli(at); t.After(d.Delivered) {
			d.Error, d.ErrorID, d.ErrorAt, d.Retry = msg, id, t, time.Time{}
			if status == bus.StatusQueued {
				d.Retry = unixMilli(next)
			}
			out[name] = d
		}
	}
	return rows.Err()
}

// Tracked is a message with how its delivery went.
type Tracked struct {
	bus.Message
	// Delivered is when the recipient got it, and TakenBy the session that
	// took it, if one did.
	Delivered time.Time
	TakenBy   string
	// Error is why the latest try failed, at ErrorAt. Retry is when the next
	// try is due while it is queued.
	Error   string
	ErrorAt time.Time
	Retry   time.Time
}

func collectTracked(rows *sql.Rows, err error) ([]Tracked, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Tracked{}
	for rows.Next() {
		var t Tracked
		var meta string
		var created, delivered, errorAt, next int64
		var priority int
		m := &t.Message
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.InReplyTo, &m.From, &m.To, &m.FromSession, &m.ToSession, &m.Content, &meta, &m.Status, &m.Attempts, &created, &priority,
			&delivered, &t.TakenBy, &t.Error, &errorAt, &next); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(meta), &m.Meta); err != nil {
			return nil, err
		}
		m.CreatedAt = time.UnixMilli(created).UTC()
		m.Priority = priorityName(priority)
		t.Delivered, t.ErrorAt = unixMilli(delivered), unixMilli(errorAt)
		if m.Status == bus.StatusQueued && t.Error != "" {
			t.Retry = unixMilli(next)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TrackThread returns every message in a thread, whoever sent it, oldest first.
func (s *SQLite) TrackThread(ctx context.Context, threadID string) ([]Tracked, error) {
	return collectTracked(s.db.QueryContext(ctx,
		`SELECT `+msgCols+`, `+trackCols+` FROM messages m WHERE m.thread_id = ? ORDER BY m.seq`, threadID))
}

// Waiting returns up to limit messages that haven't reached their recipient
// yet, oldest first, and how many there are in all.
func (s *SQLite) Waiting(ctx context.Context, limit int) ([]Tracked, int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE status IN ('queued', 'claimed')`).Scan(&n); err != nil {
		return nil, 0, err
	}
	msgs, err := collectTracked(s.db.QueryContext(ctx,
		`SELECT `+msgCols+`, `+trackCols+` FROM messages m WHERE m.status IN ('queued', 'claimed') ORDER BY m.seq LIMIT ?`, limit))
	return msgs, n, err
}

// GetState returns adapter state saved under key, or bus.ErrNotFound.
func (s *SQLite) GetState(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM state WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", bus.ErrNotFound
	}
	return v, err
}

func (s *SQLite) SetState(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// SetAgentConfig sets one config key for an agent; an empty value removes it.
// SetAgentDelivery changes how an agent gets its messages. Moving a pull agent
// to a pushed delivery sends whatever is still queued for it.
func (s *SQLite) SetAgentDelivery(ctx context.Context, name, delivery string) error {
	if _, err := s.GetAgent(ctx, name); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE agents SET delivery = ? WHERE name = ?`, delivery, name)
	return err
}

func (s *SQLite) SetAgentConfig(ctx context.Context, name, key, value string) error {
	a, err := s.GetAgent(ctx, name)
	if err != nil {
		return err
	}
	if a.Config == nil {
		a.Config = map[string]string{}
	}
	if value == "" {
		delete(a.Config, key)
	} else {
		a.Config[key] = value
	}
	cfg, err := json.Marshal(a.Config)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE agents SET config = ? WHERE name = ?`, string(cfg), name)
	return err
}
