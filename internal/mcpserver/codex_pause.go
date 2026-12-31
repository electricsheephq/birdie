package mcpserver

import (
	"context"
	"maps"
	"slices"
	"time"

	"birdie/internal/bus"
)

const (
	codexPollLimit = 10 * time.Second // for a read, beyond the wait it asked for
	codexLockLimit = 5 * time.Second  // for check_inbox, while another read runs
	codexWaitDelay = 2 * time.Second  // for a child that keeps an ended codex's output open
)

// The longest pause: a reminder can wait, a stop sign can't.
const longPause, urgentPause = time.Hour, 5 * time.Minute

var codexNow = time.Now // for tests

// backoff spaces out tries after failures: 3 s, doubling, up to a limit.
type backoff struct {
	wait  time.Duration
	until time.Time
}

func (b backoff) over() bool { return !codexNow().Before(b.until) }

func (b backoff) failed(limit time.Duration) backoff {
	wait := min(max(2*b.wait, 3*time.Second), limit)
	return backoff{wait, codexNow().Add(wait)}
}

// failed starts or doubles the pause after a queue or read that failed. Each
// p0 in msgs has a pause of its own, so that a new one is still tried at once.
func (h *codexHost) failed(msgs ...bus.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.retry = h.retry.failed(longPause)
	for _, m := range msgs {
		if m.Priority == "p0" {
			if h.urgent == nil {
				h.urgent = map[string]backoff{}
			}
			h.urgent[m.ID] = h.urgent[m.ID].failed(urgentPause)
			h.seen++ // it goes back to the inbox
		}
	}
}

// recovered ends the pause: a read worked, or a p0 went into the queue.
func (h *codexHost) recovered() {
	h.mu.Lock()
	h.retry = backoff{}
	h.mu.Unlock()
}

// queueWorks makes every p0 that failed due now: Codex takes input again.
func (h *codexHost) queueWorks() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, b := range h.urgent {
		h.urgent[id] = backoff{wait: b.wait}
	}
}

func (h *codexHost) paused() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.retry.over()
}

// urgentState says whether p0 id failed before, and whether its pause is over.
func (h *codexHost) urgentState(id string) (failed, due bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, failed := h.urgent[id]
	return failed, failed && b.over()
}

// news reports whether a claim during the pause can find a p0 to show, new or
// due again. Any other would take mail only to give it back. n counts urgent
// mail. An old daemon doesn't (-1), so there each claim is worth a try. The
// count stays the same when a new p0 takes the place of a letter read by
// someone else, so the time of the newest one tells too.
func (s *Server) news(ctx context.Context, h *codexHost) (n int, ok bool, err error) {
	n, newest, err := s.c.Urgent(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	ok = n < 0 || n > h.seen || newest > h.newestP0
	h.seen = min(h.seen, n)
	for _, b := range h.urgent {
		ok = ok || b.over()
	}
	return n, ok && err == nil, err
}

// looked notes for news what a claim left waiting: what it gave back, and what
// of n it didn't take. A due p0 that wasn't there was read some other way,
// unless the claim was cut. P0s come first, so a claim with other mail has them
// all, and so has one with all n.
func (h *codexHost) looked(msgs, given []bus.Message, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	urgent := len(slices.DeleteFunc(slices.Clone(given), func(m bus.Message) bool { return m.Priority == "p3" }))
	// An empty claim says nothing: for a moment, new mail holds up all of it.
	if len(msgs) > 0 || n == 0 {
		h.seen = max(urgent, n-len(msgs)+len(given))
	}
	whole := n > 0 && len(msgs) >= n
	for _, m := range msgs {
		if m.Priority == "p0" {
			h.newestP0 = max(h.newestP0, m.CreatedAt.UnixMilli())
		} else {
			whole = true
		}
	}
	maps.DeleteFunc(h.urgent, func(id string, b backoff) bool {
		return whole && len(msgs) > 0 && b.over() && !slices.ContainsFunc(msgs, func(m bus.Message) bool { return m.ID == id })
	})
}

// lockInbox gives up on inboxMu when the call ends or its holder seems stuck.
func (h *codexHost) lockInbox(ctx context.Context) bool {
	for limit := time.Now().Add(codexLockLimit); !h.inboxMu.TryLock(); pause(ctx, 20*time.Millisecond) {
		if ctx.Err() != nil || time.Now().After(limit) {
			return false
		}
	}
	return true
}

// pollInbox claims mail for a tool call. A silent bus must not hold a Codex chat.
func (s *Server) pollInbox(ctx context.Context, thread string, wait time.Duration) ([]bus.Message, error) {
	if _, codex := s.currentHost().(*codexHost); codex {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait+codexPollLimit)
		defer cancel()
	}
	return s.c.Inbox(ctx, thread, wait)
}
