package bus

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func (b *Bus) Acknowledge(ctx context.Context, agent, session, id, note string) error {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > MaxAckNote {
		return fmt.Errorf("%w: an ack note is at most %d characters; send a message instead", ErrInvalid, MaxAckNote)
	}
	if AsksQuestions(Message{Content: note}) || strings.HasSuffix(note, "?") || strings.HasSuffix(note, "？") {
		return fmt.Errorf("%w: an ack can't ask a question; send a message", ErrInvalid)
	}
	m, err := b.store.GetMessage(ctx, id)
	if err != nil {
		return err
	}
	if m.To != agent {
		return ErrNotFound
	}
	if IsSystemSender(m.From) {
		return fmt.Errorf("%w: birdie notices need no acknowledgement", ErrInvalid)
	}
	if note != "" && !m.ProceedAt().IsZero() {
		return fmt.Errorf("%w: this message has a deadline. An ack lets the sender go ahead, so it can't carry a note. Ack without a note to agree, or reply starting HOLD to object or ask for time.", ErrInvalid)
	}
	return b.store.MarkAcked(ctx, id, agent, session, note, b.now())
}

func (b *Bus) receipt(ctx context.Context, m Message, to Agent, labelSession func(context.Context, Agent, string) string) *Receipt {
	if m.Trace == nil || IsSystemSender(m.From) {
		return nil
	}
	state := m.Status
	if state == StatusClaimed && !m.Trace.LeaseUntil.IsZero() && !m.Trace.LeaseUntil.After(b.now()) {
		state = StatusQueued
	}
	r := &Receipt{State: state, AckedAt: m.Trace.AckedAt, AckNote: m.Trace.AckNote}
	switch state {
	case StatusQueued:
		note, cost, _ := b.deliveryNote(ctx, to, m, labelSession)
		r.Note = note
		if cost == "held" || cost == "waits" {
			r.State = "held"
		}
	case StatusClaimed:
		r.State = "showing"
	case StatusDelivered:
		if !r.AckedAt.IsZero() {
			r.State = "acked"
		}
	}
	if state == StatusClaimed || state == StatusDelivered || state == StatusReplied {
		id := m.Trace.TakenBy
		if id == "" {
			id = m.ToSession
		}
		if id != "" {
			r.Session = labelSession(ctx, to, id)
		}
	}
	if state == StatusDelivered || state == StatusReplied {
		r.DeliveredAt = m.Trace.DeliveredAt
		switch {
		case to.Delivery == "webhook" || to.Delivery == "acp":
			r.How = to.Delivery
		case m.Trace.Folded:
			r.How = "folded"
		case m.Trace.Released && m.Priority == "p3":
			r.How = "digest"
		case m.Trace.TakenBy != "":
			r.How = "turn"
		}
	}
	return r
}

// asks reports whether m asks its recipient for an answer: a question, or a decision. One that an owner
// sends is the owner's answer.
func (b *Bus) asks(ctx context.Context, m Message) bool {
	if IsSystemSender(m.From) {
		return false
	}
	if m.Meta["kind"] == "decision" {
		cfg, _ := b.DecisionFormConfig(ctx)
		return !slices.Contains(cfg.Owners, m.From)
	}
	return m.Meta["kind"] == "question" || AsksQuestions(m)
}

// awaitsAnswer reports whether m asks something or has a deadline, and its recipient has neither
// acknowledged it nor written back in its thread.
func (b *Bus) awaitsAnswer(ctx context.Context, m Message) (bool, error) {
	if IsSystemSender(m.From) || m.Status == StatusReplied || (m.ProceedAt().IsZero() && !b.asks(ctx, m)) {
		return false, nil
	}
	thread, err := b.store.Thread(ctx, m.ThreadID, m.From)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(thread, func(x Message) bool { return x.ID == m.ID })
	if i < 0 || (thread[i].Trace != nil && !thread[i].Trace.AckedAt.IsZero()) {
		return false, nil
	}
	return !slices.ContainsFunc(thread[i+1:], func(x Message) bool { return x.From == m.To && x.To == m.From }), nil
}

func (b *Bus) deadline(ctx context.Context, m Message, thread []Message, to Agent, recipientUnknown bool, now time.Time) (string, error) {
	at := m.ProceedAt()
	clock := func(t time.Time) string { return t.Local().Format("15:04") }
	i := slices.IndexFunc(thread, func(x Message) bool { return x.ID == m.ID })
	if i >= 0 {
		for _, x := range thread[i+1:] {
			own := m.From == m.To && m.FromSession != "" && x.FromSession == m.FromSession
			if !IsSystemSender(x.From) && x.From == m.To && x.To == m.From && !own {
				return "replied at " + clock(x.CreatedAt), nil
			}
		}
	}
	first, err := b.store.FirstMessageBetween(ctx, m.To, m.From, m.FromSession, m.ID)
	if err != nil {
		return "", err
	}
	if !first.IsZero() {
		return "message from recipient at " + clock(first) + ": read it", nil
	}
	if to.Delivery == "webhook" && !now.Before(at) {
		return "passed, delivered to a webhook: not consent", nil
	}
	if !m.Trace.AckedAt.IsZero() {
		return "acked at " + clock(m.Trace.AckedAt), nil
	}
	if now.Before(at) {
		return "open until " + clock(at), nil
	}
	if slices.ContainsFunc(thread, func(x Message) bool {
		return IsSystemSender(x.From) && x.InReplyTo == m.ID && x.Meta[noticeKey] == noticeUnanswered
	}) {
		return "passed, the turn that showed it ended without an answer: not consent", nil
	}
	if recipientUnknown {
		return "passed, recipient unknown: not consent", nil
	}
	delivered := m.Trace.DeliveredAt
	if (m.Status == StatusDelivered || m.Status == StatusReplied) && !delivered.IsZero() && !delivered.After(at.Add(-MinNotice)) {
		if !m.Trace.DeadlineShown {
			return "passed, nothing shows the recipient saw the deadline: not consent", nil
		}
		return "passed, delivered " + clock(delivered) + ", no reply", nil
	}
	return "passed, not delivered in time", nil
}

func (b *Bus) setReceipts(ctx context.Context, msgs []Message, threadRead bool) error {
	now := b.now()
	type recipient struct {
		agent   Agent
		unknown bool
	}
	recipients := make(map[string]recipient)
	recent := make(map[string][]Session)
	labelSession := func(ctx context.Context, to Agent, id string) string {
		sessions, ok := recent[to.Name]
		if !ok {
			sessions = b.recentLabelSessions(ctx, to)
			recent[to.Name] = sessions
		}
		return formatSessionLabel(to, id, sessions)
	}
	for i, m := range msgs {
		if m.Trace == nil || IsSystemSender(m.From) {
			continue
		}
		to, ok := recipients[m.To]
		if !ok {
			agent, err := b.store.GetAgent(ctx, m.To)
			if err != nil {
				agent = Agent{Name: m.To}
			}
			to = recipient{agent: agent, unknown: err != nil}
			recipients[m.To] = to
		}
		msgs[i].Receipt = b.receipt(ctx, m, to.agent, labelSession)
		if !m.ProceedAt().IsZero() {
			thread := msgs
			if !threadRead {
				var err error
				thread, err = b.store.Thread(ctx, m.ThreadID, m.From)
				if err != nil {
					return err
				}
			}
			result, err := b.deadline(ctx, m, thread, to.agent, to.unknown, now)
			if err != nil {
				return err
			}
			msgs[i].Receipt.Deadline = result
		}
	}
	return nil
}

func (b *Bus) ThreadWithReceipts(ctx context.Context, threadID, agent string) ([]Message, error) {
	msgs, err := b.Thread(ctx, threadID, agent)
	if err != nil {
		return nil, err
	}
	if err := b.setReceipts(ctx, msgs, true); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (b *Bus) Sent(ctx context.Context, agent, session string, since time.Time, open bool, limit int) ([]Message, error) {
	msgs, err := b.store.Sent(ctx, agent, session, since, open, limit)
	if err != nil {
		return nil, err
	}
	if err := b.setReceipts(ctx, msgs, false); err != nil {
		return nil, err
	}
	for i := range msgs {
		m := &msgs[i]
		line, _, newline := strings.Cut(m.Content, "\n")
		if newline {
			line = strings.TrimSuffix(line, "\r")
		}
		n := 0
		for end := range line {
			if n == PreviewRunes {
				line = line[:end]
				break
			}
			n++
		}
		m.Content = strings.Clone(line)
		for key := range m.Meta {
			if key != "kind" && key != "state" && key != "proceed_at" {
				delete(m.Meta, key)
			}
		}
	}
	return msgs, nil
}
