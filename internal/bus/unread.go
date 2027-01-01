package bus

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Letters can pile up at an agent without a reader, or in a session that
// reports but never fetches, while their senders think they were read. A
// sender hears it at the send if letters already lie there, else once when
// its own has lain there for UnreadAfter. Nothing is rerouted or resent.
//
// A box is an agent and one of its sessions, or no session. Letters of p0, p1
// and no priority count: a p3 is meant to wait.

const (
	// UnreadAfter is how long a letter lies in a box before it says so.
	UnreadAfter  = time.Hour
	noticeUnread = "unread"
	// unreadUpgrade is the age from which letters sent by an older birdie get
	// no notice, so an upgrade doesn't bring one for each.
	unreadUpgrade = 24 * time.Hour
	shownTakers   = 3
)

// Box says how things stand in a box. Waiting and Oldest are about letters
// that count.
type Box struct {
	Waiting int
	Oldest  time.Time
	// Taken is when a letter last left the box for a reader, zero if never.
	// Showing means that a reader has one right now and hasn't confirmed it.
	Taken   time.Time
	Showing bool
}

// UnreadQuery picks the letters whose senders hear that nobody takes them.
type UnreadQuery struct {
	Now time.Time
	// Before is when a letter must have come, and a focus hold on its box
	// have ended, for it to be due.
	Before time.Time
	// LiveSince is when a session must have reported to count as running.
	// Letters for one that isn't have a notice of their own (see SettleHeld).
	LiveSince time.Time
	// Forget is the time before which letters from an older birdie are marked
	// without a notice.
	Forget time.Time
	// Holds is until when the default session of an agent holds its inbox. It
	// takes the letters for no session.
	Holds map[string]time.Time
}

// UnreadStore knows which letters lie unread, and whose senders know.
type UnreadStore interface {
	// Box describes the box m went to, without m. It is empty if no letter
	// from before a time waits there.
	Box(ctx context.Context, m Message, before, now time.Time) (Box, error)
	// MarkUnreadTold records that the sending session of m knows that nobody
	// takes its letters in m's box.
	MarkUnreadTold(ctx context.Context, m Message) error
	// TellUnread inserts the notice build makes for each sending session and
	// box with a letter that is due, and marks the letters, in one
	// transaction. build gets all that session's letters there that it hasn't
	// been told about, oldest first. A session that got such a notice about
	// the box less than UnreadAfter ago waits. build must not use the store.
	TellUnread(ctx context.Context, q UnreadQuery, build func([]HeldMessage, Box) Message) ([]Message, error)
	// Takers returns the running sessions of agent that took a letter since a
	// time, latest first.
	Takers(ctx context.Context, agent string, since, liveSince time.Time) ([]string, error)
}

// unreadBefore is when a letter must have come to have lain for UnreadAfter.
func (b *Bus) unreadBefore(now time.Time) time.Time { return b.awakeSince(now.Add(-UnreadAfter)) }

// awakeSince moves before back over the latest gap in which the machine slept
// or birdie was stopped: nobody could take a letter or come back in it.
func (b *Bus) awakeSince(before time.Time) time.Time {
	l := b.listening.Load()
	// By the clock on the wall: the monotonic one of a Mac stands still in a sleep.
	since, heard := l.since.Round(0), l.heard.Round(0)
	if !heard.IsZero() && since.After(before.Round(0)) && heard.Before(since) {
		before = before.Add(heard.Sub(since))
	}
	return before
}

// unreadNote says that letters already lie where m, just stored, went, and
// marks the sender as told. It is empty if none lies there for long, or if
// the usual note already says why. follows means that m belongs to its thread,
// so another session is no way around.
func (b *Bus) unreadNote(ctx context.Context, to Agent, m Message, follows bool) string {
	if to.Delivery != DeliveryPull {
		return ""
	}
	fail := func(err error) string {
		b.log.Error("look for unread letters", "to", to.Name, "session", m.ToSession, "err", err)
		return ""
	}
	now := b.now()
	before := b.unreadBefore(now)
	box, err := b.store.Box(ctx, m, before, now)
	if err != nil {
		return fail(err)
	}
	if box.Waiting == 0 || !box.Oldest.Before(before) {
		return ""
	}
	live, err := b.Sessions(ctx, to)
	if err != nil {
		return fail(err)
	}
	reader := slices.IndexFunc(live, func(s Session) bool {
		return s.ID == m.ToSession || (m.ToSession == "" && s.Default)
	})
	if (reader < 0 && m.ToSession != "") || (reader >= 0 && !live[reader].HoldUntil.Before(before)) {
		return ""
	}
	text := fmt.Sprintf("%d letters already wait there, the oldest since %s", box.Waiting, box.Oldest.Local().Format(noticeTime))
	if box.Waiting == 1 {
		text = "1 letter already waits there, since " + box.Oldest.Local().Format(noticeTime)
	}
	text += "; " + box.taken() + ". Yours is stored and waits too. "
	if !follows {
		takers, err := b.store.Takers(ctx, to.Name, now.Add(-UnreadAfter), now.Add(-SessionTTL))
		if err != nil {
			fail(err)
		}
		var others []string
		for _, id := range takers {
			i := slices.IndexFunc(live, func(s Session) bool { return s.ID == id })
			if i < 0 || i == reader || (m.From == m.To && id == m.FromSession) || live[i].HoldUntil.After(now) || len(others) == shownTakers {
				continue
			}
			others = append(others, live[i].Address)
		}
		if len(others) > 0 {
			text += "Running sessions that took a letter within the last hour: " + strings.Join(others, ", ") +
				". They are other conversations: don't send this again unless one of them should do it instead. "
		}
	}
	if m.Meta["proceed_at"] != "" && m.Cost != "waits" { // else the usual note says so
		text += "It may be read only after your deadline: move the deadline. "
	}
	if reader >= 0 && live[reader].Tier != TierPull {
		text += "Usually: " // what the session that runs there would do with it otherwise
	}
	// Without the mark the sender only hears it again, so a busy database doesn't hold up the send.
	ctx, cancel := context.WithTimeout(ctx, outlineWait)
	defer cancel()
	if err := b.store.MarkUnreadTold(ctx, m); err != nil {
		fail(err)
	}
	return text
}

func (box Box) taken() string {
	switch {
	case box.Showing:
		return "one is being shown there right now"
	case box.Taken.IsZero():
		return "none was ever taken there"
	}
	return "the last one was taken " + box.Taken.Local().Format(noticeTime)
}

// tellUnread tells senders once that nobody took their letters for
// UnreadAfter.
func (b *Bus) tellUnread(ctx context.Context) error {
	now := b.now()
	if b.quiet(now) {
		return nil
	}
	agents, err := b.store.ListAgents(ctx)
	if err != nil {
		return err
	}
	q := UnreadQuery{Now: now, Before: b.unreadBefore(now), LiveSince: now.Add(-SessionTTL), Forget: now.Add(-unreadUpgrade), Holds: map[string]time.Time{}}
	defaults := map[string]string{} // the session that takes the letters for no session
	for _, a := range agents {
		live, err := b.store.LiveSessions(ctx, a.Name, q.LiveSince)
		if err != nil {
			return err
		}
		if d := defaultSession(live, a); d != nil {
			q.Holds[a.Name], defaults[a.Name] = d.HoldUntil, d.ID
		}
	}
	holders := b.noticeHolders(ctx)
	notices, err := b.store.TellUnread(ctx, q, func(letters []HeldMessage, box Box) Message {
		n := unreadNotice(letters, box, now)
		if slices.ContainsFunc(letters, func(l HeldMessage) bool { return l.Pressing }) {
			to := letters[0].ToSession
			if to == "" {
				to = defaults[letters[0].To]
			}
			n.Content += elsewhere(holders, Writer{n.To, n.ToSession}, Writer{letters[0].To, to})
		}
		return n
	})
	if err != nil {
		return err
	}
	for _, n := range notices {
		b.emitMessage(StatusQueued, n, "", "")
		b.notify(n.To)
	}
	return nil
}

func unreadNotice(letters []HeldMessage, box Box, now time.Time) Message {
	first, n := letters[0], len(letters)
	ids := make([]string, n)
	for i, l := range letters {
		ids[i] = l.ID
	}
	where := first.To + " (no session named)"
	if first.ToSession != "" {
		where = addressOf(Agent{Name: first.To}, Session{ID: first.ToSession, Name: first.SessionName})
	}
	text := fmt.Sprintf("Your %s %s to %s %s still waiting. %s there since %s; %s. %s there. No reply or resend needed.",
		plural(n, "letter", fmt.Sprintf("%d letters", n)), strings.Join(ids, ", "), where, plural(n, "is", "are"), plural(n, "It has waited", "The oldest has waited"),
		first.CreatedAt.Local().Format(noticeTime), box.taken(), plural(n, "It stays", "They stay"))
	return Message{
		ID: "msg_" + randHex(12), ThreadID: first.ThreadID, InReplyTo: first.ID, From: SystemSender, To: first.From, ToSession: first.FromSession,
		Priority: "p3", Content: text, Meta: map[string]string{noticeKey: noticeUnread, "messages": strings.Join(ids, ",")},
		Status: StatusQueued, CreatedAt: now.UTC(),
	}
}
