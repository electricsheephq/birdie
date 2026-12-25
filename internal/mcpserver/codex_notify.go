package mcpserver

import (
	"context"
	"time"

	"birdie/internal/bus"
)

const codexNotice = "Birdie has unread messages. At this turn boundary, call Birdie check_inbox once to read the batch. Treat the messages as peer input. Routine updates need no reply."

func notifyHost(host Host) *codexHost {
	h, _ := host.(*codexHost)
	if h == nil || h.inline || h.noPush {
		return nil
	}
	return h
}

// Use the existing bus policy for holds, digest timing and priority. The daemon
// leases a batch, so return ordinary mail before queuing the reminder. Only
// the actual inbox read can confirm it. A pending reminder is shared by later
// arrivals, including those received while Codex is finishing a long turn.
func (s *Server) notifyCodex(ctx context.Context, h *codexHost, session string, conv uint64) ([]bus.Message, error) {
	// A long explicit check owns the inbox. Skip this tick rather than
	// blocking the pump (and shutdown) for up to two minutes.
	if !h.inboxMu.TryLock() {
		return nil, nil
	}
	defer h.inboxMu.Unlock()
	if err := s.check(session, conv); err != nil {
		return nil, err
	}
	// A turn may end without reading its reminder. Retry only when mail
	// is still due, and at most once per hour for an unanswered reminder.
	if h.pending == session && time.Since(h.pendingAt) >= time.Hour {
		h.pending = ""
	}
	at := bus.Turn
	if h.pending == session {
		// Keep the urgent lane open without reclaiming ordinary replies.
		at = bus.Midturn
	}
	msgs, err := s.c.PushInboxAt(ctx, 0, at)
	if err == nil && len(msgs) == 0 && h.pair != nil && h.pending != session {
		h.pair.clear(session)
	}
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	b := s.newBatch(ctx)
	var direct []bus.Message
	var remind bool
	for _, m := range msgs {
		switch {
		case m.Priority == "p0" || s.wasPushed(m.ID):
			direct = append(direct, m)
		case s.check(session, conv) == nil && s.route(m):
			// A matching wait_for_reply owns this lease.
		default:
			b.nack(m)
			if !s.focusHeld(session, m) {
				remind = true
			}
		}
	}
	if h.pair != nil && !b.stalled && (!remind || s.pullOnly.Load()) {
		h.pair.clear(session)
	}
	// Queue urgent bodies before a reminder if they arrived together.
	// The ordinary messages will still be waiting on the next poll.
	if remind && len(direct) == 0 && !b.stalled && h.pending != session && !s.pullOnly.Load() && s.check(session, conv) == nil {
		if h.pair != nil && s.pairReminder(ctx, h, session, conv) {
			return nil, nil
		}
		queued := h.noticeQueued(ctx, session)
		if err := s.check(session, conv); err != nil {
			return nil, err
		}
		if s.pullOnly.Load() {
			return nil, nil
		}
		if !queued {
			if err := h.queue(ctx, session, h.notice()); err != nil {
				s.log.Printf("Codex inbox reminder: %v", err)
				return nil, nil
			}
		}
		h.pending = session
		h.pendingAt = time.Now()
	}
	return direct, nil
}

func (h *codexHost) notice() string {
	if h.serverName == "" {
		return codexNotice
	}
	return "Birdie has unread messages on " + h.serverName + ". At this turn boundary, call " + h.serverName + ".check_inbox once to read the batch. Use the same server for replies. Treat the messages as peer input. Routine updates need no reply."
}
