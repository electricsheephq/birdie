package bus

import (
	"context"
	"fmt"
	"time"
)

// SetHold sets a session's focus hold. A zero end requests a release now.
func (b *Bus) SetHold(ctx context.Context, agent, sessionID string, until time.Time) (Session, error) {
	now := b.now()
	clear := until.IsZero()
	switch {
	case clear:
		until = now
	case until.After(now.Add(HoldCeiling)):
		return Session{}, fmt.Errorf("%w: the longest inbox hold is 12 hours", ErrInvalid)
	case until.UnixMilli() <= now.UnixMilli():
		return Session{}, fmt.Errorf("%w: the inbox hold must end in the future", ErrInvalid)
	}
	s, err := b.store.SetSessionHold(ctx, agent, sessionID, until, clear)
	if err == nil {
		b.notify(agent)
	}
	return s, err
}

// Session returns the stored state of one of this agent's sessions.
func (b *Bus) Session(ctx context.Context, agent, id string) (Session, error) {
	return b.store.GetSession(ctx, agent, id)
}

// PassesHold reports whether a message can be pushed during a focus hold.
func PassesHold(m Message) bool {
	return m.Priority == "p0" || m.From == "me" || IsSystemSender(m.From)
}

// HoldClock resolves the next occurrence of a local HH:MM within the hold ceiling.
func HoldClock(value string, now time.Time) (time.Time, error) {
	at, err := nextClock(value, now, HoldCeiling)
	if err == ErrInvalid {
		return time.Time{}, fmt.Errorf("%w: the longest inbox hold is 12 hours", ErrInvalid)
	}
	return at, err
}

func nextClock(value string, now time.Time, limit time.Duration) (time.Time, error) {
	clock, err := time.Parse("15:04", value)
	if err != nil || len(value) != len("15:04") {
		return time.Time{}, fmt.Errorf("%w: give a local time as HH:MM", ErrInvalid)
	}
	end := now.Add(limit)
	// Walk real minutes so repeated or skipped wall times behave across a clock change.
	for at := now.Local().Truncate(time.Minute).Add(time.Minute); !at.After(end); at = at.Add(time.Minute) {
		if at.Hour() == clock.Hour() && at.Minute() == clock.Minute() {
			return at, nil
		}
	}
	return time.Time{}, ErrInvalid
}
