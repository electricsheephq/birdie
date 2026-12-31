package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"birdie/internal/bus"
)

// Like the board's tables, an older birdie ignores these.
const refusalSchema = `
CREATE TABLE IF NOT EXISTS refusals (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	at           INTEGER NOT NULL,
	sender       TEXT NOT NULL,
	from_session TEXT NOT NULL,
	recipient    TEXT NOT NULL,
	to_session   TEXT NOT NULL,
	-- when to_session stopped: its own row forgets that as soon as it reports again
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

func (s *SQLite) AddRefusal(ctx context.Context, r bus.Refusal, repeatSince time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// A repeat that the session was already told about is news again, so only an untold row takes it.
		res, err := tx.ExecContext(ctx, `UPDATE refusals SET at = ?, stopped_at = ?
			WHERE recipient = ? AND to_session = ? AND told = 0 AND sender = ? AND from_session = ? AND subject = ? AND at >= ?`,
			r.At.UnixMilli(), r.StoppedAt.UnixMilli(), r.To, r.ToSession, r.From, r.FromSession, r.Subject, repeatSince.UnixMilli())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO refusals (at, sender, from_session, recipient, to_session, stopped_at, kind, priority, subject)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.At.UnixMilli(), r.From, r.FromSession, r.To, r.ToSession, r.StoppedAt.UnixMilli(), r.Kind, r.Priority, r.Subject); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM refusals WHERE id IN (SELECT id FROM refusals WHERE recipient = ? AND to_session = ?
			ORDER BY at DESC, id DESC LIMIT -1 OFFSET ?)`, r.To, r.ToSession, bus.MaxRefusals)
		return err
	})
}

func (s *SQLite) TellRefused(ctx context.Context, agent, session string, build func([]bus.Refusal) bus.Message) (*bus.Message, error) {
	// Every heartbeat asks, so the usual answer takes no write lock.
	var any bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM refusals WHERE recipient = ? AND to_session = ? AND told = 0)`,
		agent, session).Scan(&any); err != nil || !any {
		return nil, err
	}
	var notice *bus.Message
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		refused, err := collect(func(r scanner) (bus.Refusal, error) {
			f := bus.Refusal{To: agent, ToSession: session}
			var at, stopped int64
			err := r.Scan(&at, &f.From, &f.FromSession, &stopped, &f.Kind, &f.Priority, &f.Subject, &f.FromName)
			f.At, f.StoppedAt = unixMilli(at), unixMilli(stopped)
			return f, err
		})(tx.QueryContext(ctx, `UPDATE refusals SET told = 1 WHERE recipient = ? AND to_session = ? AND told = 0
			RETURNING at, sender, from_session, stopped_at, kind, priority, subject,
				COALESCE((SELECT name FROM sessions s WHERE s.agent = refusals.sender AND s.id = refusals.from_session), '')`, agent, session))
		if err != nil || len(refused) == 0 {
			return err
		}
		slices.SortStableFunc(refused, func(x, y bus.Refusal) int { return cmp.Compare(x.At.UnixMilli(), y.At.UnixMilli()) })
		m := build(refused)
		notice = &m
		return insertMessage(ctx, tx, m)
	})
	if err != nil {
		return nil, err
	}
	return notice, nil
}

func (s *SQLite) Wanted(ctx context.Context, agent, session string, since, now time.Time) (bus.Wanted, error) {
	var w bus.Wanted
	var at int64
	err := s.db.QueryRowContext(ctx, `WITH w AS (
			SELECT at, sender, from_session, 1 AS refused FROM refusals WHERE recipient = ?1 AND to_session = ?2 AND at >= ?3
			UNION ALL
			SELECT m.created_at, m.sender, m.from_session, 0 FROM messages m WHERE m.recipient = ?1 AND m.to_session = ?2
				AND m.status IN ('queued', 'claimed') AND (m.status = 'queued' OR (m.lease_until > 0 AND m.lease_until <= ?4))
				AND m.sender NOT IN (?5, ?6))
		SELECT w.at, w.sender, w.from_session, COALESCE(s.name, ''), SUM(w.refused) OVER (), SUM(1 - w.refused) OVER ()
		FROM w LEFT JOIN sessions s ON s.agent = w.sender AND s.id = w.from_session ORDER BY w.at DESC LIMIT 1`,
		agent, session, since.UnixMilli(), now.UnixMilli(), bus.SystemSender, bus.LegacySystemSender).
		Scan(&at, &w.Last.From, &w.Last.FromSession, &w.Last.FromName, &w.Refused, &w.Waiting)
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

func (s *SQLite) ForgetRefusals(ctx context.Context, before time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM refusals WHERE at < ?`, before.UnixMilli()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM closed_told WHERE stopped_at < ?1 AND told_at < ?1`, before.UnixMilli())
	return err
}
