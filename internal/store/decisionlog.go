package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"birdie/internal/bus"
)

func (s *SQLite) DecisionMessages(ctx context.Context, after int64, limit int) ([]bus.DecisionMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+msgCols+`, m.seq FROM messages m WHERE m.seq > ? ORDER BY m.seq LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []bus.DecisionMessage
	for rows.Next() {
		var seq int64
		message, err := scanMessage(decisionSeqScanner{rows, &seq})
		if err != nil {
			return nil, err
		}
		messages = append(messages, bus.DecisionMessage{Message: message, Seq: seq})
	}
	return messages, rows.Err()
}

type decisionSeqScanner struct {
	scanner
	seq *int64
}

func (s decisionSeqScanner) Scan(dest ...any) error {
	return s.scanner.Scan(append(dest, s.seq)...)
}

func (s *SQLite) InsertDecision(ctx context.Context, d bus.DecisionAsk) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO decisions (message_id, message_seq, thread_id, sender, from_session, recipient, asked_at,
			ask, reply_options, recommend, target, door, undo, wait, confidence, gaps, form, request_text)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO NOTHING`,
		d.ID, d.Seq, d.ThreadID, d.From, d.FromSession, d.To, d.CreatedAt.UnixMilli(),
		d.Ask, d.ReplyOptions, d.Recommend, d.Target, d.Door, d.Undo, d.Wait, d.Confidence, d.Gaps, d.Form, d.Content); err != nil {
		return err
	}
	// A replay of an old ask must not undo a later supersession.
	if _, err := tx.ExecContext(ctx, `
		UPDATE decisions SET superseded_by = ?
		WHERE thread_id = ? AND sender = ? AND answered_at IS NULL AND message_seq < ?
		AND COALESCE((SELECT newer.message_seq FROM decisions newer WHERE newer.message_id = decisions.superseded_by), 0) < ?`,
		d.ID, d.ThreadID, d.From, d.Seq, d.Seq); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) AnswerDecision(ctx context.Context, d bus.DecisionReply) error {
	args := []any{
		sql.Named("at", d.CreatedAt.UnixMilli()), sql.Named("reply", d.ID), sql.Named("verdict", d.Verdict),
		sql.Named("parsed", d.VerdictParsed), sql.Named("yes", d.Approved), sql.Named("no", d.NotApproved),
		sql.Named("tag", d.LogTag), sql.Named("text", d.Content), sql.Named("parent", d.InReplyTo),
		sql.Named("owner", d.From), sql.Named("thread", d.ThreadID), sql.Named("seq", d.Seq),
	}
	// A reply to a logged ask is about that ask alone, so it never answers another one.
	var direct bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM decisions
		WHERE message_id = :parent AND recipient = :owner AND message_seq < :seq)`, args...).Scan(&direct); err != nil {
		return err
	}
	// It replaces an answer taken from the thread, never a direct one. The replaced message
	// stays used: the daemon reads all of history again at start, and the result must not change.
	// Storage sequence breaks timestamp ties and keeps a replay from matching later asks.
	match := `answered_at IS NULL AND message_id = (SELECT message_id FROM decisions
		WHERE thread_id = :thread AND recipient = :owner AND answered_at IS NULL
		AND message_seq < :seq AND asked_at <= :at ORDER BY asked_at DESC, message_seq DESC LIMIT 1)`
	if direct {
		match = `message_id = :parent AND (answered_at IS NULL OR NOT answer_direct)`
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE decisions SET answered_at = :at, reply_id = :reply, answer_direct = :direct,
			displaced_reply = CASE WHEN answered_at IS NULL THEN displaced_reply ELSE reply_id END,
			verdict = :verdict, verdict_parsed = :parsed, approved = :yes, not_approved = :no,
			log_tag = :tag, answer_text = :text
		WHERE `+match+`
		AND NOT EXISTS (SELECT 1 FROM decisions WHERE reply_id = :reply OR displaced_reply = :reply)`,
		append(args, sql.Named("direct", direct))...)
	return err
}

type DecisionMatch struct {
	Date      string `json:"date"`
	Verdict   string `json:"verdict"`
	Target    string `json:"target"`
	Sender    string `json:"sender"`
	Recipient string `json:"recipient"`
	MessageID string `json:"message_id"`
	Ask       string `json:"ask"`
}

func SearchDecisions(ctx context.Context, path string, terms []string, limit int) ([]DecisionMatch, error) {
	matches := []DecisionMatch{}
	if len(terms) == 0 {
		return matches, nil
	}
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	}
	db, err := openReportDB(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `
		SELECT d.asked_at, CASE WHEN d.answered_at IS NULL THEN 'no answer' ELSE d.verdict END,
			d.target, d.sender, d.recipient, d.message_id, d.ask
		FROM decisions_fts JOIN decisions d ON d.message_seq = decisions_fts.rowid
		WHERE decisions_fts MATCH ?
		ORDER BY bm25(decisions_fts), d.asked_at DESC, d.message_seq DESC LIMIT ?`,
		// Any term may match: bm25 ranks the rows that match the most terms first.
		strings.Join(quoted, " OR "), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var match DecisionMatch
		var askedAt int64
		if err := rows.Scan(&askedAt, &match.Verdict, &match.Target, &match.Sender, &match.Recipient, &match.MessageID, &match.Ask); err != nil {
			return nil, err
		}
		match.Date = time.UnixMilli(askedAt).UTC().Format(time.DateOnly)
		match.Ask = strings.Join(strings.Fields(match.Ask), " ")
		matches = append(matches, match)
	}
	return matches, rows.Err()
}
