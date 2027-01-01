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

// slept is the condition for a notice that brings a letter back. Nearly all
// mail ends the check at the sender.
const slept = `(m.sender = '` + bus.SystemSender + `' AND json_extract(m.meta, '$.notice') IS '` + bus.NoticeSlept + `')`

// answered is the condition for an answer by the session reader to a letter in
// m's thread. It names the letter or one of its reminders: other mail in the
// thread says nothing about this letter, which must not vanish for it. No
// notice is made for a letter that has an answer, so both come after m. Their
// thread is mostly shorter than what that session has sent since.
func answered(letter, reader string) string {
	return `EXISTS (SELECT 1 FROM messages r INDEXED BY messages_thread WHERE r.sender = m.recipient AND r.from_session = ` + reader + ` AND r.seq > m.seq AND r.thread_id = m.thread_id
		AND (r.in_reply_to = ` + letter + ` OR EXISTS (SELECT 1 FROM messages n WHERE n.id = r.in_reply_to AND n.in_reply_to = ` + letter + ` AND n.sender = '` + bus.SystemSender + `')))`
}

// notForMe keeps such a notice from everybody but the session that put the
// letter to sleep, and from that one too once it has answered, whichever
// program stored the answer. Its argument is the session that reads.
var notForMe = `(` + slept + ` AND (m.to_session != ? OR ` + answered("m.in_reply_to", "m.to_session") + `))`

func (s *SQLite) ChangeSleep(ctx context.Context, id string, now time.Time, change func(*bus.Sleep) (*bus.Message, error)) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// This write comes first: it keeps other programs from writing between the read and the change.
		if _, err := tx.ExecContext(ctx, `UPDATE sleeps SET told = told WHERE message_id = ?`, id); err != nil {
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
				`+answered("m.id", "m.taken_by")+`,
				EXISTS (SELECT 1 FROM messages m WHERE m.id = z.notice_id AND `+waiting+`),
				NOT EXISTS (SELECT 1 FROM sessions WHERE agent = m.recipient AND id = m.taken_by AND ended_at = 0 AND last_seen >= ?),
				EXISTS (SELECT 1 FROM messages f WHERE f.recipient = m.recipient AND f.status = 'claimed' AND f.lease_until > ? AND f.folded_into IN (m.id, NULLIF(z.notice_id, ''))),
				COALESCE(z.number, 0), COALESCE(z.slept_at, 0), COALESCE(z.wake_at, 0), COALESCE(z.woke_at, 0), COALESCE(z.notice_id, ''), COALESCE(z.told, 0), COALESCE(z.refused, 0)
			FROM messages m LEFT JOIN sleeps z ON z.message_id = m.id WHERE m.id = ? ORDER BY z.number DESC LIMIT 1`, now.UnixMilli(), now.Add(-bus.SessionTTL).UnixMilli(), now.UnixMilli(), id).
			Scan(&l.FromName, &l.Answered, &l.Queued, &l.Gone, &l.Shared, &l.Number, &slept, &wake, &woke, &l.Notice, &l.Told, &l.Refused); err != nil {
			return err
		}
		l.SleptAt, l.WakeAt, l.WokeAt = unixMilli(slept), unixMilli(wake), unixMilli(woke)
		before, claimed := l.Notice, l.Status == bus.StatusClaimed
		notice, err := change(&l)
		if err != nil {
			return err
		}
		if l.Notice != before { // expired, since any other end says that somebody took it
			if l.Queued {
				_, err = tx.ExecContext(ctx, `UPDATE messages SET status = 'expired', lease_until = 0 WHERE id = ?`, before)
			} else {
				_, err = settleClaim(ctx, tx, before, l.To, 0, now)
			}
			if err != nil {
				return err
			}
		}
		if claimed && l.Status == bus.StatusDelivered {
			if _, err := settleClaim(ctx, tx, id, l.To, 0, now); err != nil {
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

// Every reply asks this, so it reads by primary key only.
const remindersQuery = `SELECT z.message_id FROM sleeps z CROSS JOIN messages m ON m.id = z.notice_id
	WHERE z.message_id IN (?1, (SELECT in_reply_to FROM messages WHERE id = ?1)) AND ` + waiting

func (s *SQLite) QueuedReminders(ctx context.Context, answers string, now time.Time) ([]string, error) {
	return settledIDs(s.db.QueryContext(ctx, remindersQuery, answers, now.UnixMilli()))
}

// Like the other sweeps, it starts from the mail that waits.
var idleQuery = `SELECT z.message_id, z.notice_id FROM agents a CROSS JOIN messages m ON m.recipient = a.name
	CROSS JOIN sleeps z ON z.message_id = m.in_reply_to AND z.notice_id = m.id LEFT JOIN sessions s ON s.agent = m.recipient AND s.id = m.to_session
	WHERE m.status IN ('queued', 'claimed') AND ` + slept + ` AND ` + waiting + `
		AND ((z.told = 0 AND (s.id IS NULL OR s.ended_at > 0 OR s.last_seen < ?)) OR ` + answered("m.in_reply_to", "m.to_session") + `)`

func (s *SQLite) IdleReminders(ctx context.Context, now, liveSince time.Time) ([]bus.Sleep, error) {
	return collect(func(r scanner) (l bus.Sleep, err error) {
		err = r.Scan(&l.ID, &l.Notice)
		return l, err
	})(s.db.QueryContext(ctx, idleQuery, now.UnixMilli(), liveSince.UnixMilli()))
}

const holdsQuery = `SELECT EXISTS (SELECT 1 FROM board_roles WHERE name = ? AND agent = ? AND session = ?)`

func (s *SQLite) HoldsRole(ctx context.Context, name, agent, session string) (holds bool, err error) {
	err = s.db.QueryRowContext(ctx, holdsQuery, name, agent, session).Scan(&holds)
	return holds, err
}
