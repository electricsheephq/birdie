package bus

import (
	"context"
	"fmt"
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
		note, cost := b.deliveryNote(ctx, to, m, labelSession)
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

func (b *Bus) setReceipts(ctx context.Context, msgs []Message) {
	recipients := make(map[string]Agent)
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
			var err error
			to, err = b.store.GetAgent(ctx, m.To)
			if err != nil {
				to = Agent{Name: m.To}
			}
			recipients[m.To] = to
		}
		msgs[i].Receipt = b.receipt(ctx, m, to, labelSession)
	}
}

func (b *Bus) ThreadWithReceipts(ctx context.Context, threadID, agent string) ([]Message, error) {
	msgs, err := b.Thread(ctx, threadID, agent)
	if err != nil {
		return nil, err
	}
	b.setReceipts(ctx, msgs)
	return msgs, nil
}

func (b *Bus) Sent(ctx context.Context, agent, session string, since time.Time, open bool, limit int) ([]Message, error) {
	msgs, err := b.store.Sent(ctx, agent, session, since, open, limit)
	if err != nil {
		return nil, err
	}
	b.setReceipts(ctx, msgs)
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
			if key != "kind" && key != "state" {
				delete(m.Meta, key)
			}
		}
	}
	return msgs, nil
}
