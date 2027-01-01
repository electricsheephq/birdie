package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"birdie/internal/bus"
)

const lastSeq = `(SELECT COALESCE(MAX(seq), 0) FROM messages)`

// Like the board's tables, an older birdie ignores these.
const refusalSchema = `
CREATE TABLE IF NOT EXISTS refusals (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	at           INTEGER NOT NULL,
	sender       TEXT NOT NULL,
	from_session TEXT NOT NULL,
	recipient    TEXT NOT NULL,
	to_session   TEXT NOT NULL,
	-- when to_session stopped: its own row forgets that as soon as it reports again.
	-- Without a to_session, when the letter was first refused
	stopped_at   INTEGER NOT NULL,
	kind         TEXT NOT NULL,
	priority     TEXT NOT NULL,
	subject      TEXT NOT NULL,
	told         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS refusals_session ON refusals(recipient, to_session, told);
CREATE TABLE IF NOT EXISTS closed_told (
	agent      TEXT NOT NULL,
	session    TEXT NOT NULL,
	role       TEXT NOT NULL,
	stopped_at INTEGER NOT NULL,
	told_at    INTEGER NOT NULL,
	message_id TEXT NOT NULL,
	PRIMARY KEY (agent, session, role)
);
`

// Letters that name no session of the recipient. Those that named one that
// isn't there stay untold, so a look for the others must not read them.
const refusalIndex = `
CREATE INDEX IF NOT EXISTS refusals_nobody ON refusals(recipient, asked, told) WHERE to_session = '';
`

func (s *SQLite) AddRefusal(ctx context.Context, r bus.Refusal) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return addRefusal(ctx, tx, r, nil) })
}

// urgentSoFar is a row's count of urgent letters. An older birdie left it at 0,
// so its rows go by their priority and kind.
const urgentSoFar = `(CASE WHEN urgent = 0 AND (priority IN ('p0', 'p1') OR kind IN ('question', 'decision')) THEN times ELSE urgent END)`

// asksInText is bus.AsksQuestions for message m: an agent can turn off that such
// a letter is raised to p1.
var asksInText = fmt.Sprintf(`substr(lower(ltrim(substr(m.content, 1, 4096), %s)), 1, %d) = '%s'`, spaceChars, len(bus.ClarifyMarker), bus.ClarifyMarker)

// addRefusal adds r to the row of the same letter that no session was told
// about, or as a new one. after is its after_seq, nil for the last message now.
func addRefusal(ctx context.Context, tx *sql.Tx, r bus.Refusal, after any) error {
	res, err := tx.ExecContext(ctx, `UPDATE refusals SET times = times + ?1, urgent = `+urgentSoFar+` + ?11, after_seq = MAX(after_seq, COALESCE(?2, `+lastSeq+`)),
			at = CASE to_session WHEN '' THEN MAX(at, ?3) ELSE ?3 END, stopped_at = CASE to_session WHEN '' THEN MIN(stopped_at, ?4) ELSE ?4 END
		WHERE id = (SELECT id FROM refusals WHERE recipient = ?5 AND to_session = ?6 AND asked = ?7 AND told = 0
			AND sender = ?8 AND from_session = ?9 AND subject = ?10 ORDER BY at DESC, id DESC LIMIT 1)`,
		max(r.Times, 1), after, r.At.UnixMilli(), r.StoppedAt.UnixMilli(), r.To, r.ToSession, r.Asked, r.From, r.FromSession, r.Subject, r.Urgent)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO refusals (at, sender, from_session, recipient, to_session, asked, stopped_at, kind, priority, subject, times, urgent, after_seq)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, `+lastSeq+`))`, r.At.UnixMilli(), r.From, r.FromSession, r.To, r.ToSession, r.Asked, r.StoppedAt.UnixMilli(),
		r.Kind, r.Priority, r.Subject, max(r.Times, 1), r.Urgent, after); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM refusals WHERE id IN (SELECT id FROM refusals WHERE recipient = ? AND to_session = ?
		ORDER BY at DESC, id DESC LIMIT -1 OFFSET ?)`, r.To, r.ToSession, bus.MaxRefusals)
	return err
}

func (s *SQLite) SettleRefused(ctx context.Context, now, liveSince time.Time) error {
	const taken = `COALESCE((SELECT status FROM messages m WHERE m.id = r.notice), '') NOT IN ('queued', 'claimed')`
	// Every sweep and every closed session asks, so the usual answer takes no write lock.
	var told bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM refusals WHERE to_session = '' AND notice != '')`).Scan(&told); err != nil || !told {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// told_at stays, for the time between two letters to a role.
		for _, q := range []string{
			`UPDATE closed_told SET stopped_at = 0 WHERE session = '' AND agent IN (SELECT recipient FROM refusals r WHERE to_session = '' AND notice != '' AND ` + taken + `)`,
			`UPDATE refusals AS r SET notice = '' WHERE to_session = '' AND notice != '' AND ` + taken,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		var after []int64
		var notices []string
		left, err := collect(func(r scanner) (bus.Refusal, error) {
			var seq int64
			var notice string
			f, err := scanRefusal(withMore{r, []any{&seq, &notice}})
			after, notices = append(after, seq), append(notices, notice)
			return f, err
		})(tx.QueryContext(ctx, `DELETE FROM refusals WHERE to_session = '' AND notice != '' AND EXISTS (SELECT 1 FROM messages m
			LEFT JOIN sessions s ON s.agent = m.recipient AND s.id = m.to_session
			WHERE m.id = refusals.notice AND `+waiting+` AND (s.id IS NULL OR s.ended_at > 0 OR s.last_seen < ?)) RETURNING `+refusalCols+`, after_seq, notice`, now.UnixMilli(), liveSince.UnixMilli()))
		if err != nil {
			return err
		}
		for i, r := range left {
			if err := addRefusal(ctx, tx, r, after[i]); err != nil {
				return err
			}
			// The next notice says the same, so this one must not wait on.
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET status = 'expired', lease_until = 0 WHERE id = ?`, notices[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// Every heartbeat asks this, so the usual answer takes no write lock.
const untoldQuery = `SELECT EXISTS (SELECT 1 FROM refusals WHERE recipient = ?1 AND to_session = ?2 AND told = 0),
	EXISTS (SELECT 1 FROM refusals WHERE recipient = ?1 AND to_session = '' AND asked = '' AND told = 0)`

func (s *SQLite) Untold(ctx context.Context, agent, session string) (own, alone bool, err error) {
	err = s.db.QueryRowContext(ctx, untoldQuery, agent, session).Scan(&own, &alone)
	return own, alone, err
}

const refusalCols = `id, at, sender, from_session, recipient, to_session, asked, stopped_at, kind, priority, subject, times, urgent,
	COALESCE((SELECT name FROM sessions s WHERE s.agent = refusals.sender AND s.id = refusals.from_session), '')`

func scanRefusal(r scanner) (bus.Refusal, error) {
	var f bus.Refusal
	var at, stopped int64
	err := r.Scan(&f.ID, &at, &f.From, &f.FromSession, &f.To, &f.ToSession, &f.Asked, &stopped, &f.Kind, &f.Priority, &f.Subject, &f.Times, &f.Urgent, &f.FromName)
	f.At, f.StoppedAt = unixMilli(at), unixMilli(stopped)
	return f, err
}

func (s *SQLite) TellRefused(ctx context.Context, agent, session string, build func([]bus.Refusal) bus.Message) (*bus.Message, error) {
	var notice *bus.Message
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		refused, err := collect(scanRefusal)(tx.QueryContext(ctx, `UPDATE refusals SET told = 1 WHERE recipient = ? AND to_session = ? AND asked = '' AND told = 0
			RETURNING `+refusalCols, agent, session))
		if err != nil || len(refused) == 0 {
			return err
		}
		slices.SortStableFunc(refused, func(x, y bus.Refusal) int { return cmp.Compare(x.At.UnixMilli(), y.At.UnixMilli()) })
		m := build(refused)
		notice = &m
		for _, r := range refused {
			if _, err := tx.ExecContext(ctx, `UPDATE refusals SET notice = ? WHERE id = ?`, m.ID, r.ID); err != nil {
				return err
			}
		}
		return insertMessage(ctx, tx, m)
	})
	if err != nil {
		return nil, err
	}
	return notice, nil
}

func (s *SQLite) RefusedByNobody(ctx context.Context) ([]bus.Refusal, error) {
	return collect(scanRefusal)(s.db.QueryContext(ctx, `SELECT `+refusalCols+` FROM refusals WHERE to_session = '' AND told = 0 ORDER BY at, id`))
}

const gotThroughQuery = `SELECT m.created_at FROM refusals r CROSS JOIN messages m INDEXED BY messages_sent
	ON m.sender = r.sender AND m.from_session = r.from_session AND m.seq > r.after_seq
	WHERE r.id = ? AND m.recipient = r.recipient ORDER BY m.seq LIMIT 1`

func (s *SQLite) GotThrough(ctx context.Context, id int64) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, gotThroughQuery, id).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return unixMilli(at), err
}

func (s *SQLite) Wanted(ctx context.Context, agent, session string, since, now time.Time) (bus.Wanted, error) {
	var w bus.Wanted
	var at int64
	err := s.db.QueryRowContext(ctx, `WITH w AS (
			SELECT at, sender, from_session, times AS refused, 0 AS waiting,
				`+urgentSoFar+` AS urgent
			FROM refusals WHERE recipient = ?1 AND to_session = ?2 AND (at >= ?3
				OR EXISTS (SELECT 1 FROM messages m WHERE m.id = refusals.notice AND (m.status = 'queued' OR (m.status = 'claimed' AND m.lease_until > 0 AND m.lease_until <= ?4))))
			UNION ALL
			SELECT m.created_at, m.sender, m.from_session, 0, 1, (`+pressing+` OR m.sender = 'me' OR `+asksInText+`) FROM messages m WHERE m.recipient = ?1 AND m.to_session = ?2
				AND m.status IN ('queued', 'claimed') AND (m.status = 'queued' OR (m.lease_until > 0 AND m.lease_until <= ?4))
				AND m.sender NOT IN (?5, ?6))
		SELECT w.at, w.sender, w.from_session, COALESCE(s.name, ''), SUM(w.refused) OVER (), SUM(w.waiting) OVER (), SUM(w.urgent) OVER ()
		FROM w LEFT JOIN sessions s ON s.agent = w.sender AND s.id = w.from_session ORDER BY w.at DESC LIMIT 1`,
		agent, session, since.UnixMilli(), now.UnixMilli(), bus.SystemSender, bus.LegacySystemSender).
		Scan(&at, &w.Last.From, &w.Last.FromSession, &w.Last.FromName, &w.Refused, &w.Waiting, &w.Urgent)
	if errors.Is(err, sql.ErrNoRows) {
		return w, nil
	}
	w.Last.At = unixMilli(at)
	return w, err
}

func (s *SQLite) ClosedTold(ctx context.Context, r bus.Role, now time.Time) (map[bus.Writer]time.Time, time.Time, error) {
	stops := map[bus.Writer]time.Time{}
	var last time.Time
	_, err := collect(func(row scanner) (struct{}, error) {
		var w bus.Writer
		var stopped, told int64
		err := row.Scan(&w.Agent, &w.Session, &stopped, &told)
		if t := unixMilli(stopped); t.After(stops[w]) {
			stops[w] = t
		}
		if t := unixMilli(told); t.After(last) {
			last = t
		}
		return struct{}{}, err
	})(s.db.QueryContext(ctx, `SELECT t.agent, t.session, t.stopped_at, t.told_at FROM closed_told t LEFT JOIN messages m ON m.id = t.message_id
		WHERE ((m.recipient = ? AND m.to_session = ?) OR (t.role = ? AND NOT COALESCE(`+waiting+`, 0))) AND t.told_at <= ?`,
		r.Agent, r.Session, r.Name, now.UnixMilli(), now.Add(time.Minute).UnixMilli()))
	return stops, last, err
}

func (s *SQLite) TellClosed(ctx context.Context, role string, closed []bus.Session, m bus.Message) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, c := range closed {
			// A clock set back can end a session before it last reported.
			stopped := max(c.StoppedAt().UnixMilli(), c.LastSeen.UnixMilli())
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO closed_told (agent, session, role, stopped_at, told_at, message_id) VALUES (?, ?, ?, ?, ?, ?)`,
				c.Agent, c.ID, role, stopped, m.CreatedAt.UnixMilli(), m.ID); err != nil {
				return err
			}
		}
		return insertMessage(ctx, tx, m)
	})
}

func (s *SQLite) ForgetRefusals(ctx context.Context, before, now time.Time) error {
	// Dates from the future mean that the clock was set back since. Without a
	// session there is no later stop to start over from, so they become now.
	for _, q := range []string{
		`UPDATE refusals SET at = ?1, stopped_at = MIN(stopped_at, ?1) WHERE to_session = '' AND at > ?2`,
		`UPDATE closed_told SET told_at = ?1, stopped_at = MIN(stopped_at, ?1) WHERE (session = '' OR session LIKE '/%') AND told_at > ?2`,
	} {
		if _, err := s.db.ExecContext(ctx, q, now.UnixMilli(), now.Add(time.Minute).UnixMilli()); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM refusals WHERE at < ?`, before.UnixMilli()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM closed_told WHERE stopped_at < ?1 AND told_at < ?1`, before.UnixMilli())
	return err
}
