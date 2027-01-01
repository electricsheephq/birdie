package mcpserver

import (
	"cmp"
	"context"
	"slices"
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
	if h.spent.Swap(false) {
		h.pending = ""
	}
	// A turn may end without reading its reminder. Retry only when mail
	// is still due, and at most once per hour for an unanswered reminder.
	if h.pending == session && codexNow().Sub(h.pendingAt) >= time.Hour {
		h.pending, h.overdue = "", true
	}
	poll, cancel := context.WithTimeout(ctx, codexPollLimit)
	defer cancel()
	paused, urgent := h.paused(), 0
	if paused {
		if h.pair != nil && h.pair.wait.session == session {
			s.pairReminder(ctx, h, session, conv) // only keeps its hint fresh
		}
		var reads uint64
		if h.long != nil {
			reads = h.long.reads.Load()
		}
		n, ok, err := s.news(poll, h)
		if err != nil || !ok {
			if err == nil && h.long != nil && s.check(session, conv) == nil {
				s.sampleHint(poll, h, session, conv, &pausedCount{n, reads})
			}
			return nil, err
		}
		urgent = n
	}
	at := bus.Turn
	if h.pending == session || paused {
		// Keep the urgent lane open without reclaiming ordinary replies.
		at = bus.Midturn
	}
	msgs, err := s.c.PushInboxAt(poll, 0, at)
	if err != nil {
		return nil, err
	}
	b := s.newBatch(ctx)
	var direct, given []bus.Message
	var anchor string // first ordinary message still due
	var all []string  // and every one of them
	// The check for a p0 that failed can take a while, so a new one goes out
	// before any check, and each poll makes only one.
	later := slices.ContainsFunc(msgs, func(m bus.Message) bool {
		failed, _ := h.urgentState(m.ID)
		return m.Priority == "p0" && !failed
	})
	for _, m := range msgs {
		failed, due := h.urgentState(m.ID)
		check := due && !s.wasPushed(m.ID)
		if check {
			due, check, later = !later, !later, true
		}
		switch {
		case check && s.inspectQueue(ctx, h, session, nil, false, messageHeader(m)).found:
			// The try that failed did hand it over.
			s.remember(m, conv)
			b.ack(m)
			if h.long != nil {
				h.long.queuedP0(session, []bus.Message{m})
			}
		case m.Priority == "p0" && (due || !failed) || s.wasPushed(m.ID):
			direct = append(direct, m)
		case s.check(session, conv) == nil && s.route(m):
			// A matching wait_for_reply owns this lease.
		default:
			b.nack(m)
			given = append(given, m)
			if !failed && !s.focusHeld(session, m) {
				anchor = cmp.Or(anchor, m.ID)
				all = append(all, m.ID)
			}
		}
	}
	h.looked(msgs, given, urgent)
	if h.long != nil && len(direct) == 0 && !b.stalled && s.check(session, conv) == nil {
		s.sampleHint(poll, h, session, conv, nil)
	}
	if h.pair != nil && at == bus.Turn && !b.stalled && (anchor == "" || s.pullOnly.Load()) {
		if len(msgs) == 0 && !s.pullOnly.Load() {
			h.pair.suspend(session, time.Now())
		} else {
			h.pair.clear(session)
		}
	}
	// Queue urgent bodies before a reminder if they arrived together.
	// The ordinary messages will still be waiting on the next poll.
	if anchor != "" && len(direct) == 0 && !b.stalled && at == bus.Turn && !s.pullOnly.Load() && s.check(session, conv) == nil {
		if h.pair != nil {
			same := anchor
			if slices.Contains(all, h.pair.gap.anchor) {
				same = h.pair.gap.anchor // a more urgent one can have come in front of it
			}
			h.pair.resume(session, conv, same, time.Now())
			handled := s.pairReminder(ctx, h, session, conv)
			if h.pair.wait.session == session {
				h.pair.wait.anchor = anchor
				h.pair.wait.conv = conv
			}
			if handled {
				return nil, nil
			}
		}
		found := s.inspectQueue(ctx, h, session, nil, false, "").own
		if err := s.check(session, conv); err != nil {
			return nil, err
		}
		if s.pullOnly.Load() {
			return nil, nil
		}
		if !found {
			if err := h.queue(ctx, session, h.notice()); err != nil {
				s.log.Printf("Codex inbox reminder: %v", err)
				h.failed()
				return nil, nil
			}
		}
		s.reminded(h, session, codexNow(), found)
	}
	return direct, nil
}

// reminded notes a reminder just queued, or found in the queue. One stuck there
// is logged once: nothing else says that this chat doesn't get to its mail.
func (s *Server) reminded(h *codexHost, session string, at time.Time, found bool) {
	if found && h.overdue && !h.stuck {
		s.log.Printf("A reminder has been in Codex's queue for over an hour. Not adding a second one.")
	}
	h.stuck = found && (h.stuck || h.overdue)
	h.pending, h.pendingAt, h.overdue = session, at, false
}

func (h *codexHost) notice() string {
	if h.serverName == "" {
		return codexNotice
	}
	return "Birdie has unread messages on " + h.serverName + ". At this turn boundary, call " + h.serverName + ".check_inbox once to read the batch. Use the same server for replies. Treat the messages as peer input. Routine updates need no reply."
}
