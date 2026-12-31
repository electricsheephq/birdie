package bus

import (
	"context"
	"errors"
	"time"
)

// Asleep exposes asleep to the tests.
var Asleep = asleep

// Woke exposes Bus.woke to the tests.
func (b *Bus) Woke(last, now time.Time) { b.woke(last, now) }

// Sweep runs what the bus does every expireEvery.
func (b *Bus) Sweep(ctx context.Context) error {
	b.expireHeld(ctx)
	b.noticeHeld(ctx, true)
	return errors.Join(b.wakeLetters(ctx), b.tellClosed(ctx), b.tellUnread(ctx), b.tellSlept(ctx))
}

// WakeLetters runs what the bus does every few seconds for letters that sleep.
func (b *Bus) WakeLetters(ctx context.Context) error { return b.wakeLetters(ctx) }

// TellSlept is the part of Sweep that is about them.
func (b *Bus) TellSlept(ctx context.Context) error { return b.tellSlept(ctx) }

// WatchWakeups lets a test detect a wake even when there's no mail to take.
func (b *Bus) WatchWakeups(agent string) (<-chan struct{}, func()) {
	ch := b.subscribe(agent)
	return ch, func() { b.unsubscribe(agent, ch) }
}
