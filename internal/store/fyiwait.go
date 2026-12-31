package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"birdie/internal/bus"
)

// Kinds of inbox_releases rows, in the digest column. Besides 0 (a p1 in a running turn) and 1 (a
// digest), fyi_wait writes two that no other rule may take for mail that was handed over.
const (
	// skippedDigest is a digest that was due but held only waiting mail. All other mail goes as if
	// it had been sent, so that waiting mail never moves the times of the rest.
	skippedDigest = 2
	// asideRelease is waiting mail that joined a running turn alone.
	asideRelease = 3
)

// waitingMail is the mail that fyi_wait keeps from starting a release.
type waitingMail struct {
	seqs    string // the rows as an SQL list, empty when there are none
	oldest  int64  // when the first of them was sent
	expired bool   // some mail has waited as long as it may, and now counts like any p3
}

// contentHead is the start of a message, enough for bus.AsksQuestions.
var contentHead = fmt.Sprintf(`substr(ltrim(m.content, %s), 1, %d)`, spaceChars, len(bus.ClarifyMarker))

// findWaiting looks among the p3 that where selects. bus decides what may wait, here as in the notes to senders.
func findWaiting(ctx context.Context, tx *sql.Tx, f bus.ClaimFilter, where string, args []any, now time.Time) (w waitingMail, err error) {
	if f.FYIWait <= 0 {
		return w, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.seq, m.sender, `+contentHead+`, m.meta, m.created_at
		FROM messages m WHERE`+where+` AND m.priority = 3`, args...)
	if err != nil {
		return w, err
	}
	defer rows.Close()
	cutoff := now.Add(-f.FYIWait).UnixMilli()
	var seqs []string
	for rows.Next() {
		var seq, created int64
		var meta string
		m := bus.Message{Priority: "p3"}
		if err := rows.Scan(&seq, &m.From, &m.Content, &meta, &created); err != nil {
			return w, err
		}
		if err := json.Unmarshal([]byte(meta), &m.Meta); err != nil {
			return w, err
		}
		switch {
		case !f.GoesAlong(m):
		case created <= cutoff:
			w.expired = true
		default:
			seqs = append(seqs, strconv.FormatInt(seq, 10))
			if w.oldest == 0 || created < w.oldest {
				w.oldest = created
			}
		}
	}
	w.seqs = strings.Join(seqs, ", ")
	return w, rows.Err()
}

// alone reports whether where selects nothing but waiting mail.
func (w waitingMail) alone(ctx context.Context, tx *sql.Tx, where string, args []any) (bool, error) {
	if w.seqs == "" {
		return false, nil
	}
	var other bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE`+where+` AND m.seq NOT IN (`+w.seqs+`))`, args...).Scan(&other)
	return !other, err
}
