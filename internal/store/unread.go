package store

import (
	"context"
	"database/sql"
	"time"

	"birdie/internal/bus"
)

// Both cover only the rows they are for, so claims and other queries over all
// mail don't use them. The first holds all that boxQuery asks for: in the rows
// themselves the content comes before it.
const unreadIndexes = `
CREATE INDEX IF NOT EXISTS messages_waiting ON messages(recipient, to_session, created_at, priority, status, lease_until, sender, id) WHERE status IN ('queued', 'claimed');
CREATE INDEX IF NOT EXISTS messages_taken ON messages(recipient, to_session, delivered_at) WHERE delivered_at IS NOT NULL;
`

// unreadLetter is the condition for a letter that counts as unread (see
// bus.Box). Its argument is the time now.
const unreadLetter = `(m.priority IN (-1, 0, 1) AND m.sender NOT IN ('` + bus.SystemSender + `', '` + bus.LegacySystemSender + `') AND ` + waiting + `)`

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Every send asks this, and nearly always the answer is no.
const oldQuery = `SELECT EXISTS (SELECT 1 FROM messages m WHERE m.recipient = ? AND m.to_session = ? AND m.created_at < ?
	AND m.priority IN (-1, 0, 1) AND m.status IN ('queued', 'claimed'))`

func (s *SQLite) Box(ctx context.Context, m bus.Message, before, now time.Time) (bus.Box, error) {
	var old bool
	if err := s.db.QueryRowContext(ctx, oldQuery, m.To, m.ToSession, before.UnixMilli()).Scan(&old); err != nil || !old {
		return bus.Box{}, err
	}
	return box(ctx, s.db, m, now)
}

const boxQuery = `SELECT COUNT(CASE WHEN unread THEN 1 END), COALESCE(MIN(CASE WHEN unread THEN created_at END), 0), COALESCE(MAX(showing), 0),
		COALESCE((SELECT delivered_at FROM messages WHERE recipient = ? AND to_session = ? AND delivered_at IS NOT NULL ORDER BY delivered_at DESC LIMIT 1), 0)
	FROM (SELECT m.created_at, m.id != ? AND ` + unreadLetter + ` AS unread, NOT ` + waiting + ` AS showing
		FROM messages m WHERE m.recipient = ? AND m.to_session = ? AND m.status IN ('queued', 'claimed'))`

func box(ctx context.Context, db querier, m bus.Message, now time.Time) (bus.Box, error) {
	var b bus.Box
	var oldest, taken int64
	err := db.QueryRowContext(ctx, boxQuery, m.To, m.ToSession, m.ID, now.UnixMilli(), now.UnixMilli(), m.To, m.ToSession).
		Scan(&b.Waiting, &oldest, &b.Showing, &taken)
	b.Oldest, b.Taken = unixMilli(oldest), unixMilli(taken)
	return b, err
}

func (s *SQLite) MarkUnreadTold(ctx context.Context, m bus.Message) error {
	_, err := s.db.ExecContext(ctx, `UPDATE messages SET unread_told = 1 WHERE recipient = ? AND to_session = ? AND status IN ('queued', 'claimed')
		AND sender = ? AND from_session = ?`, m.To, m.ToSession, m.From, m.FromSession)
	return err
}

const takersQuery = `SELECT s.id FROM sessions s CROSS JOIN messages m
	ON m.recipient = s.agent AND m.to_session IN ('', s.id) AND m.delivered_at >= ? AND m.taken_by = s.id
	WHERE s.agent = ? AND s.ended_at = 0 AND s.last_seen >= ?
	GROUP BY s.id ORDER BY MAX(m.delivered_at) DESC`

func (s *SQLite) Takers(ctx context.Context, agent string, since, liveSince time.Time) ([]string, error) {
	return settledIDs(s.db.QueryContext(ctx, takersQuery, since.UnixMilli(), agent, liveSince.UnixMilli()))
}

func (s *SQLite) TellUnread(ctx context.Context, q bus.UnreadQuery, build func([]bus.HeldMessage, bus.Box) bus.Message) ([]bus.Message, error) {
	type key struct{ from, fromSession, to, toSession string }
	type group struct {
		letters []bus.HeldMessage
		due     bool
	}
	var notices []bus.Message
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var order []key
		groups := map[key]*group{}
		var told []string
		_, err := collect(func(r scanner) (struct{}, error) {
			var l bus.HeldMessage
			var created, hold int64
			var older bool
			err := r.Scan(&l.ID, &l.ThreadID, &l.From, &l.FromSession, &l.To, &l.ToSession, &created, &l.SessionName, &hold, &older, &l.Pressing)
			l.CreatedAt = unixMilli(created)
			if older && l.CreatedAt.Before(q.Forget) {
				told = append(told, l.ID)
				return struct{}{}, err
			}
			k := key{l.From, l.FromSession, l.To, l.ToSession}
			g := groups[k]
			if g == nil {
				g = &group{}
				groups[k], order = g, append(order, k)
			}
			until := unixMilli(hold)
			if l.ToSession == "" {
				until = q.Holds[l.To]
			}
			g.letters = append(g.letters, l)
			g.due = g.due || (l.CreatedAt.Before(q.Before) && until.Before(q.Before))
			return struct{}{}, err
		})(tx.QueryContext(ctx, `SELECT m.id, m.thread_id, m.sender, m.from_session, m.recipient, m.to_session, m.created_at,
				COALESCE(s.name, ''), COALESCE(s.hold_until, 0), m.unread_told IS NULL, `+pressing+`
			FROM agents a CROSS JOIN messages m ON m.recipient = a.name LEFT JOIN sessions s ON s.agent = m.recipient AND s.id = m.to_session
			WHERE a.delivery = 'pull' AND m.status IN ('queued', 'claimed') AND `+unreadLetter+`
				AND m.from_session != '' AND m.held_at = 0 AND COALESCE(m.unread_told, 0) = 0
				AND (m.to_session = '' OR (s.ended_at = 0 AND s.last_seen >= ?))
			ORDER BY m.seq`, q.Now.UnixMilli(), q.LiveSince.UnixMilli()))
		if err != nil {
			return err
		}
		for _, k := range order {
			g := groups[k]
			if !g.due {
				continue
			}
			// A letter that was claimed and given back can come due soon after
			// a notice about the others. A notice from the future means that
			// the clock was set back: don't wait for it to catch up.
			var recent bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages n JOIN messages l ON l.id = n.in_reply_to
				WHERE n.recipient = ? AND n.to_session = ? AND n.sender = ? AND n.created_at > ? AND n.created_at <= ?
					AND json_extract(n.meta, '$.notice') = 'unread' AND l.recipient = ? AND l.to_session = ?)`,
				k.from, k.fromSession, bus.SystemSender, q.Now.Add(-bus.UnreadAfter).UnixMilli(), q.Now.UnixMilli(), k.to, k.toSession).Scan(&recent); err != nil {
				return err
			}
			if recent {
				continue
			}
			b, err := box(ctx, tx, bus.Message{To: k.to, ToSession: k.toSession}, q.Now)
			if err != nil {
				return err
			}
			n := build(g.letters, b)
			if err := insertMessage(ctx, tx, n); err != nil {
				return err
			}
			notices = append(notices, n)
			for _, l := range g.letters {
				told = append(told, l.ID)
			}
		}
		for _, id := range told {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET unread_told = 1 WHERE id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return notices, nil
}
