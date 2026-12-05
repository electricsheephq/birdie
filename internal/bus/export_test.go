package bus

import "time"

// Asleep exposes asleep to the tests.
var Asleep = asleep

// Woke exposes Bus.woke to the tests.
func (b *Bus) Woke(last, now time.Time) { b.woke(last, now) }

// WatchWakeups lets a test detect a wake even when there's no mail to take.
func (b *Bus) WatchWakeups(agent string) (<-chan struct{}, func()) {
	ch := b.subscribe(agent)
	return ch, func() { b.unsubscribe(agent, ch) }
}
