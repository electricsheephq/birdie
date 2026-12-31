package store

import (
	"context"
	"database/sql"
	"time"

	"birdie/internal/bus"
)

// Like the board's tables, an older birdie ignores this one. The reader isn't
// in it: that is the letter's taken_by, which follows a session to its real id
// also while an older birdie runs.
const sleepSchema = `
CREATE TABLE IF NOT EXISTS sleeps (
	message_id TEXT NOT NULL,
	number     INTEGER NOT NULL,
	slept_at   INTEGER NOT NULL, -- the first call of this sleep
	wake_at    INTEGER NOT NULL,
	woke_at    INTEGER NOT NULL, -- 0 while it sleeps
	notice_id  TEXT NOT NULL,    -- '' after it woke: its reader answered before taking one
	told       INTEGER NOT NULL, -- the sender knows that the reader closed before taking the notice
	refused    INTEGER NOT NULL, -- calls after the last sleep it may have
	PRIMARY KEY (message_id, number)
);
CREATE INDEX IF NOT EXISTS sleeps_due ON sleeps(woke_at, wake_at);
`

func (s *SQLite) ChangeSleep(ctx context.Context, id string, now, forget time.Time, change func(*bus.Sleep) (*bus.Message, error)) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// This write comes first: it keeps other programs from writing between the read and the change.
		if _, err := tx.ExecContext(ctx, `DELETE FROM sleeps WHERE woke_at > 0 AND woke_at < ?`, forget.UnixMilli()); err != nil {
			return err
		}
		msgs, err := collectTraced(tx.QueryContext(ctx, `SELECT `+msgCols+`, `+traceCols+` FROM messages m WHERE m.id = ?`, id))
		if err != nil {
			return err
		} else if len(msgs) == 0 {
			return bus.ErrNotFound
		}
		l := bus.Sleep{Message: msgs[0]}
		var slept, wake, woke int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT name FROM sessions WHERE agent = m.sender AND id = m.from_session), ''),
				-- An answer names the letter or one of its reminders. Other mail in the
				-- thread says nothing about this letter, which must not vanish for it.
				EXISTS (SELECT 1 FROM messages r WHERE r.thread_id = m.thread_id AND r.sender = m.recipient AND r.from_session = m.taken_by AND (r.in_reply_to = m.id
					OR r.in_reply_to IN (SELECT n.id FROM messages n WHERE n.thread_id = m.thread_id AND n.in_reply_to = m.id AND n.sender = ?))),
				EXISTS (SELECT 1 FROM messages m WHERE m.id = z.notice_id AND `+waiting+`),
				COALESCE(z.number, 0), COALESCE(z.slept_at, 0), COALESCE(z.wake_at, 0), COALESCE(z.woke_at, 0), COALESCE(z.notice_id, ''), COALESCE(z.told, 0), COALESCE(z.refused, 0)
			FROM messages m LEFT JOIN sleeps z ON z.message_id = m.id WHERE m.id = ? ORDER BY z.number DESC LIMIT 1`, bus.SystemSender, now.UnixMilli(), id).
			Scan(&l.FromName, &l.Answered, &l.Queued, &l.Number, &slept, &wake, &woke, &l.Notice, &l.Told, &l.Refused); err != nil {
			return err
		}
		l.SleptAt, l.WakeAt, l.WokeAt = unixMilli(slept), unixMilli(wake), unixMilli(woke)
		before := l.Notice
		notice, err := change(&l)
		if err != nil {
			return err
		}
		if l.Queued && l.Notice != before { // expired, since any other end says that somebody took it
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET status = 'expired', lease_until = 0 WHERE id = ?`, before); err != nil {
				return err
			}
		}
		if notice != nil {
			if err := insertMessage(ctx, tx, *notice); err != nil {
				return err
			}
		}
		woke = 0
		if !l.WokeAt.IsZero() {
			woke = l.WokeAt.UnixMilli()
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sleeps (message_id, number, slept_at, wake_at, woke_at, notice_id, told, refused) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, l.Number, l.SleptAt.UnixMilli(), l.WakeAt.UnixMilli(), woke, l.Notice, l.Told, l.Refused)
		return err
	})
}

func (s *SQLite) DueSleeps(ctx context.Context, now, future time.Time) ([]string, error) {
	return settledIDs(s.db.QueryContext(ctx, `SELECT message_id FROM sleeps WHERE woke_at = 0 AND (wake_at <= ? OR slept_at > ?) ORDER BY wake_at`,
		now.UnixMilli(), future.UnixMilli()))
}

func (s *SQLite) QueuedReminders(ctx context.Context, thread, agent, session string, now time.Time) ([]string, error) {
	return settledIDs(s.db.QueryContext(ctx, `SELECT z.message_id FROM messages m CROSS JOIN sleeps z ON z.message_id = m.in_reply_to AND z.notice_id = m.id
		WHERE m.thread_id = ? AND m.sender = ? AND m.recipient = ? AND m.to_session = ? AND `+waiting, thread, bus.SystemSender, agent, session, now.UnixMilli()))
}

func (s *SQLite) StrandedSleeps(ctx context.Context, now, liveSince time.Time) ([]string, error) {
	return settledIDs(s.db.QueryContext(ctx, `SELECT z.message_id FROM sleeps z CROSS JOIN messages m ON m.id = z.notice_id
		LEFT JOIN sessions s ON s.agent = m.recipient AND s.id = m.to_session
		WHERE z.told = 0 AND `+waiting+` AND (s.id IS NULL OR s.ended_at > 0 OR s.last_seen < ?)
			AND z.number = (SELECT MAX(number) FROM sleeps WHERE message_id = z.message_id)`, now.UnixMilli(), liveSince.UnixMilli()))
}
