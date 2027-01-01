package bus_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func report(t *testing.T, b *bus.Bus, agent, id, name, tier string, active time.Time) {
	t.Helper()
	if err := b.ReportSession(context.Background(), agent, id, bus.SessionInput{Name: name, Tier: tier, ActiveAt: active}); err != nil {
		t.Fatal(err)
	}
}

// picksSession has agent pick a session itself for a message addressed to it
// alone, as every agent did before claude stopped (see bus.PicksSession).
func picksSession(t *testing.T, st *store.SQLite, agent string) {
	t.Helper()
	if err := st.SetAgentConfig(context.Background(), agent, "fallback", "on"); err != nil {
		t.Fatal(err)
	}
}

func take(t *testing.T, b *bus.Bus, agent, session string) []bus.Message {
	t.Helper()
	msgs, err := b.ReceiveFor(context.Background(), bus.ReceiveInput{Agent: agent, Session: session, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func TestParseAddress(t *testing.T) {
	for in, want := range map[string]bus.Address{
		"claude":            {Agent: "claude"},
		"claude/api":        {Agent: "claude", Session: "api"},
		"claude/api@laptop": {Agent: "claude", Session: "api", Node: "laptop"},
		"claude@laptop":     {Agent: "claude", Node: "laptop"},
	} {
		got, err := bus.ParseAddress(in)
		if err != nil || got != want || got.String() != in {
			t.Errorf("ParseAddress(%q) = %+v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "/x", "claude/", "claude@", "claude/a b"} {
		if _, err := bus.ParseAddress(bad); !errors.Is(err, bus.ErrInvalid) {
			t.Errorf("ParseAddress(%q): err = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestOtherMachinesAreRefusedForNow(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	_, err := b.Send(context.Background(), "alice", bus.SendInput{To: "bob@laptop", Content: "hi"})
	if !errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "this machine") {
		t.Fatalf("err = %v", err)
	}
}

func TestSystemSenderIsReserved(t *testing.T) {
	if bus.ValidName(bus.SystemSender) {
		t.Fatal("an agent must not be able to take the bus's own name")
	}
}

func TestNewConversationsGoToTheDefaultSession(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	now := time.Now()
	report(t, b, "claude", "old", "old", bus.TierPush, now.Add(-time.Hour))
	report(t, b, "claude", "new", "new", bus.TierPush, now)
	report(t, b, "claude", "headless", "cli", bus.TierPull, now.Add(time.Second))

	m, err := b.Send(ctx, "alice", bus.SendInput{To: "claude", Content: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Note, "Claude Code · new gets this right away") {
		t.Fatalf("note = %q", m.Note)
	}
	// A session that can't see it soon doesn't win just by being most recent.
	if got := take(t, b, "claude", "headless"); len(got) != 0 {
		t.Fatalf("pull session took %+v", got)
	}
	if got := take(t, b, "claude", "old"); len(got) != 0 {
		t.Fatalf("old session took %+v", got)
	}
	if got := take(t, b, "claude", "new"); len(got) != 1 {
		t.Fatalf("default session got %+v", got)
	}

	// A chosen default wins, by name, across restarts of that session.
	if err := st.SetAgentConfig(ctx, "claude", "default_session", "old"); err != nil {
		t.Fatal(err)
	}
	b.Send(ctx, "alice", bus.SendInput{To: "claude", Content: "again"})
	if got := take(t, b, "claude", "new"); len(got) != 0 {
		t.Fatalf("new session took %+v", got)
	}
	if got := take(t, b, "claude", "old"); len(got) != 1 {
		t.Fatalf("chosen session got %+v", got)
	}
}

func TestAnswersGoBackToTheSessionThatAsked(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "asker", "asker", bus.TierPush, now.Add(-time.Hour))
	report(t, b, "claude", "listener", "listener", bus.TierPush, now)

	q, err := b.Send(ctx, "claude", bus.SendInput{To: "bot", Content: "question", FromSession: "asker"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: q.ID, Content: "answer"})
	if err != nil || a.ToSession != "asker" {
		t.Fatalf("answer = %+v, %v", a, err)
	}
	if got := take(t, b, "claude", "listener"); len(got) != 0 {
		t.Fatalf("the default session took another session's answer: %+v", got)
	}
	if got := take(t, b, "claude", "asker"); len(got) != 1 {
		t.Fatalf("asker got %+v", got)
	}

	// If the asker has gone, its answer waits for it rather than falling to
	// the default session, which never saw the question.
	b.Send(ctx, "bot", bus.SendInput{InReplyTo: q.ID, Content: "one more thing"})
	if err := b.EndSession(ctx, "claude", "asker"); err != nil {
		t.Fatal(err)
	}
	if got := take(t, b, "claude", "listener"); len(got) != 0 {
		t.Fatalf("the default session took a closed session's answer: %+v", got)
	}
	// The pin delivers it, not being the default: listener stays the default.
	if err := st.SetAgentConfig(ctx, "claude", "default_session", "listener"); err != nil {
		t.Fatal(err)
	}
	report(t, b, "claude", "asker", "asker", bus.TierPush, time.Now())
	if got := take(t, b, "claude", "asker"); len(got) != 1 {
		t.Fatalf("the asker came back and got %+v", got)
	}
}

func TestAnswersPreferTheLiveAskerOverADifferentExplicitSession(t *testing.T) {
	const overrideNote = "This answer goes to the session that asked (Claude Code · desk), not Claude Code · listener. To reach Claude Code · listener instead, send with thread_id and no in_reply_to."
	for _, tc := range []struct {
		name, to, wantSession                                string
		followUp, unpinned, threadOnly, newMessage, wantNote bool
	}{
		{name: "different session", to: "claude/listener", wantSession: "asker", wantNote: true},
		{name: "bare agent", to: "claude", wantSession: "asker"},
		{name: "omitted recipient", wantSession: "asker"},
		{name: "same session", to: "claude/desk", wantSession: "asker"},
		{name: "follow-up to own message", to: "claude/listener-id", wantSession: "listener-id", followUp: true},
		{name: "bare follow-up to own message", to: "claude", wantSession: "asker", followUp: true},
		{name: "parent without a session", to: "claude/listener", wantSession: "listener-id", unpinned: true},
		{name: "follow-up by thread ID", to: "claude/listener", wantSession: "listener-id", threadOnly: true},
		{name: "new message", to: "claude/listener", wantSession: "listener-id", newMessage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, st := newBus(t)
			addAgent(t, st, "eva", nil)
			addAgent(t, st, "claude", nil)
			now := time.Now()
			report(t, b, "claude", "asker", "desk", bus.TierPush, now)
			report(t, b, "claude", "listener-id", "listener", bus.TierPush, now)

			in := bus.SendInput{To: tc.to, Content: "answer"}
			if !tc.newMessage {
				from := "claude"
				request := bus.SendInput{To: "eva", Content: "question", FromSession: "asker"}
				if tc.unpinned {
					request.FromSession = ""
				}
				if tc.followUp {
					from = "eva"
					request.To, request.FromSession = "claude/desk", ""
				}
				parent, err := b.Send(ctx, from, request)
				if err != nil {
					t.Fatal(err)
				}
				if tc.followUp {
					take(t, b, "claude", "asker")
				}
				if tc.threadOnly {
					in.ThreadID = parent.ThreadID
				} else {
					in.InReplyTo = parent.ID
				}
			}

			got, err := b.Send(ctx, "eva", in)
			if err != nil {
				t.Fatal(err)
			}
			if got.ToSession != tc.wantSession {
				t.Errorf("sent to %q, want %q", got.ToSession, tc.wantSession)
			}
			if tc.wantNote && !strings.HasSuffix(got.Note, overrideNote) {
				t.Errorf("note %q does not end with %q", got.Note, overrideNote)
			}
			if !tc.wantNote && strings.Contains(got.Note, "This answer goes to") {
				t.Errorf("unexpected override in note %q", got.Note)
			}
			if tc.wantNote {
				if msgs := take(t, b, "claude", "listener-id"); len(msgs) != 0 {
					t.Errorf("listener got %+v", msgs)
				}
				msgs := take(t, b, "claude", tc.wantSession)
				if len(msgs) != 1 || msgs[0].ID != got.ID {
					t.Errorf("pinned session got %+v, want %s", msgs, got.ID)
				}
			}
		})
	}
}

func TestSameAgentRepliesGoToTheExplicitSession(t *testing.T) {
	for _, tc := range []struct {
		name, parentFrom, parentTo, parentSession string
	}{
		{name: "hand-off after a bot message", parentFrom: "eva", parentTo: "claude/desk"},
		{name: "follow-up to own question", parentFrom: "claude", parentTo: "eva", parentSession: "asker"},
		{name: "self-addressed thread", parentFrom: "claude", parentTo: "claude/desk", parentSession: "asker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, st := newBus(t)
			addAgent(t, st, "eva", nil)
			addAgent(t, st, "claude", nil)
			now := time.Now()
			report(t, b, "claude", "asker", "desk", bus.TierPush, now)
			report(t, b, "claude", "listener-id", "listener", bus.TierPush, now)

			parent, err := b.Send(ctx, tc.parentFrom, bus.SendInput{
				To: tc.parentTo, FromSession: tc.parentSession, Content: "parent message",
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := b.Send(ctx, "claude", bus.SendInput{
				To: "claude/listener", FromSession: "asker", InReplyTo: parent.ID, Content: "hand-off",
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.ToSession != "listener-id" || strings.Contains(got.Note, "This answer goes to") {
				t.Errorf("sent to %q with note %q, want listener-id and no override note", got.ToSession, got.Note)
			}
			if msgs := take(t, b, "claude", "listener-id"); len(msgs) != 1 || msgs[0].ID != got.ID {
				t.Errorf("listener got %+v, want %s", msgs, got.ID)
			}
		})
	}
}

func TestAnswersToAnEndedAskerGoToTheExplicitRunningSession(t *testing.T) {
	for _, tc := range []struct {
		name, to, wantSession string
	}{
		{name: "different session", to: "claude/listener", wantSession: "listener-id"},
		{name: "asker restarted under the same name", to: "claude/desk", wantSession: "asker-restarted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, st := newBus(t)
			addAgent(t, st, "eva", nil)
			addAgent(t, st, "claude", nil)
			report(t, b, "claude", "asker", "desk", bus.TierPush, time.Now())
			parent, err := b.Send(ctx, "claude", bus.SendInput{
				To: "eva", FromSession: "asker", Content: "question",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := b.EndSession(ctx, "claude", "asker"); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			report(t, b, "claude", "listener-id", "listener", bus.TierPush, now)
			report(t, b, "claude", "asker-restarted", "desk", bus.TierPush, now)

			got, err := b.Send(ctx, "eva", bus.SendInput{To: tc.to, InReplyTo: parent.ID, Content: "answer"})
			if err != nil {
				t.Fatal(err)
			}
			if got.ToSession != tc.wantSession || got.Held != "" || strings.Contains(got.Note, "This answer goes to") {
				t.Errorf("sent to %q with hold %q and note %q, want %q without a hold or override", got.ToSession, got.Held, got.Note, tc.wantSession)
			}
			if msgs := take(t, b, "claude", tc.wantSession); len(msgs) != 1 || msgs[0].ID != got.ID {
				t.Errorf("explicit session got %+v, want %s", msgs, got.ID)
			}
		})
	}
}

// A session without birdie can still send from the command line, and then nothing says where an answer goes.
func TestAnAnswerWithoutAReturnAddressSaysThatNoOneGetsIt(t *testing.T) {
	ctx := t.Context()
	b, st := newBus(t)
	addAgent(t, st, "eva", nil)
	addAgent(t, st, "claude", nil)
	report(t, b, "claude", "one", "one", bus.TierPush, time.Now())
	report(t, b, "claude", "two", "two", bus.TierPush, time.Now())
	q, err := b.Send(ctx, "claude", bus.SendInput{To: "eva", Content: "question"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Send(ctx, "eva", bus.SendInput{InReplyTo: q.ID, Content: "yes"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.Note, "no open session gets this by itself") || !strings.Contains(a.Note, "wait_for_reply on this thread") {
		t.Errorf("note = %q", a.Note)
	}
	if got := take(t, b, "claude", "one"); len(got) != 0 {
		t.Errorf("an inbox check got %+v", got)
	}
	if got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: "one", Thread: q.ThreadID, Lease: time.Minute}); err != nil || len(got) != 1 {
		t.Errorf("a wait on the thread got %+v, %v", got, err)
	}
}

// An answer sent after its session closed must not reach a session opened
// since, however recent: issue #1.
func TestAnswerToAClosedSessionWaitsForIt(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "eva", nil)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	report(t, b, "claude", "oneshot", "oneshot", bus.TierPush, time.Now())

	q, err := b.Send(ctx, "claude", bus.SendInput{To: "eva", Content: "question", FromSession: "oneshot"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EndSession(ctx, "claude", "oneshot"); err != nil {
		t.Fatal(err)
	}
	a, err := b.Send(ctx, "eva", bus.SendInput{InReplyTo: q.ID, Content: "go ahead with that"})
	if err != nil || a.ToSession != "oneshot" {
		t.Fatalf("answer = %+v, %v", a, err)
	}
	if !strings.Contains(a.Note, "oneshot has no birdie right now") || !strings.Contains(a.Note, "unless one waits on this thread") {
		t.Fatalf("note = %q", a.Note)
	}

	report(t, b, "claude", "fresh", "fresh", bus.TierPush, time.Now())
	if n, err := b.Unread(ctx, bus.ReceiveInput{Agent: "claude", Session: "fresh"}); err != nil || n != 0 {
		t.Fatalf("unread in the new session = %d, %v", n, err)
	}
	if got := take(t, b, "claude", "fresh"); len(got) != 0 {
		t.Fatalf("the new default session took the answer: %+v", got)
	}
	// New conversations still go to the default.
	if _, err := b.Send(ctx, "eva", bus.SendInput{To: "claude", Content: "new topic"}); err != nil {
		t.Fatal(err)
	}
	if got := take(t, b, "claude", "fresh"); len(got) != 1 || got[0].Content != "new topic" {
		t.Fatalf("default session got %+v", got)
	}

	// Waiting on the thread names it, so that can still collect the answer.
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: "fresh", Thread: q.ThreadID, Lease: time.Minute})
	if err != nil || len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("thread wait got %+v, %v", got, err)
	}
}

// A session that stops reporting without closing counts as gone too.
func TestAnswerToALapsedSessionWaitsForIt(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "eva", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "asker", "asker", bus.TierPush, now)
	q, err := b.Send(ctx, "claude", bus.SendInput{To: "eva", Content: "question", FromSession: "asker"})
	if err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * bus.SessionTTL)
	if err := st.UpsertSession(ctx, bus.Session{Agent: "claude", ID: "asker", Name: "asker", Tier: bus.TierPush, ActiveAt: old, LastSeen: old}); err != nil {
		t.Fatal(err)
	}
	report(t, b, "claude", "fresh", "fresh", bus.TierPush, now)
	a, err := b.Send(ctx, "eva", bus.SendInput{InReplyTo: q.ID, Content: "answer"})
	if err != nil || !strings.Contains(a.Note, "no longer open") {
		t.Fatalf("answer = %+v, %v", a, err)
	}
	if got := take(t, b, "claude", "fresh"); len(got) != 0 {
		t.Fatalf("the default session took a lapsed session's answer: %+v", got)
	}
	if err := st.SetAgentConfig(ctx, "claude", "default_session", "fresh"); err != nil {
		t.Fatal(err)
	}
	report(t, b, "claude", "asker", "asker", bus.TierPush, time.Now())
	if got := take(t, b, "claude", "asker"); len(got) != 1 {
		t.Fatalf("the asker came back and got %+v", got)
	}
}

// A follow-up that names only the thread goes where an answer would.
func TestThreadFollowUpsGoToTheSessionInTheThread(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	now := time.Now()
	report(t, b, "claude", "asker", "asker", bus.TierPush, now.Add(-time.Hour))
	report(t, b, "claude", "listener", "listener", bus.TierPush, now)

	q, err := b.Send(ctx, "claude", bus.SendInput{To: "bot", Content: "question", FromSession: "asker"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: q.ThreadID, Content: "and another thing"})
	if err != nil || f.ToSession != "asker" {
		t.Fatalf("follow-up = %+v, %v", f, err)
	}
	if got := take(t, b, "claude", "listener"); len(got) != 0 {
		t.Fatalf("the default session took a follow-up: %+v", got)
	}
	if got := take(t, b, "claude", "asker"); len(got) != 1 {
		t.Fatalf("asker got %+v", got)
	}

	// A thread no session of claude has been in yet is still a new conversation.
	n, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: "thr_custom", Content: "hello"})
	if err != nil || n.ToSession != "" {
		t.Fatalf("new thread = %+v, %v", n, err)
	}
	if got := take(t, b, "claude", "listener"); len(got) != 1 {
		t.Fatalf("default session got %+v", got)
	}
}

func TestSessionsSayWhatTheyAreDoing(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "claude", nil)
	for id, in := range map[string]bus.SessionInput{
		"s1": {Name: "api", State: bus.StateWaiting, Branch: "fix/login"},
		"s2": {Name: "web", State: "dreaming", Branch: "bad\x1b[31m"},
	} {
		if err := b.ReportSession(ctx, "claude", id, in); err != nil {
			t.Fatal(err)
		}
	}
	agents, err := b.Agents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bus.Session{}
	for _, s := range agents[0].Sessions {
		got[s.ID] = s
	}
	if s := got["s1"]; s.State != bus.StateWaiting || s.Branch != "fix/login" {
		t.Fatalf("s1 = %+v", s)
	}
	// What this version can't use is dropped, not refused.
	if s := got["s2"]; s.State != "" || s.Branch != "" {
		t.Fatalf("s2 = %+v", s)
	}
}

func TestClosedSessionsAreListedAfterRunningOnes(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	now := time.Now()
	report(t, b, "claude", "old", "old", bus.TierPush, now.Add(-time.Hour))
	report(t, b, "claude", "gone", "gone", bus.TierPush, now)
	report(t, b, "claude", "new", "new", bus.TierPush, now.Add(-time.Minute))
	if err := b.EndSession(ctx, "claude", "gone"); err != nil {
		t.Fatal(err)
	}

	a, _ := st.GetAgent(ctx, "claude")
	live, err := b.Sessions(ctx, a)
	if err != nil || len(live) != 2 {
		t.Fatalf("live = %+v, %v", live, err)
	}
	recent, err := b.RecentSessions(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, s := range recent {
		order = append(order, s.ID)
	}
	if strings.Join(order, " ") != "new old gone" {
		t.Fatalf("order = %v", order)
	}
	if !recent[0].Default || recent[2].Live(time.Now()) || recent[2].EndedAt.IsZero() {
		t.Fatalf("recent = %+v", recent)
	}
}

func TestAddressingOneSession(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "s1", "api", bus.TierPush, now)
	report(t, b, "claude", "s2", "web", bus.TierPush, now.Add(-time.Minute))
	report(t, b, "claude", "s3", "web", bus.TierPush, now.Add(-2*time.Minute))
	report(t, b, "claude", "s4", "docs", bus.TierPush, now)
	if err := b.EndSession(ctx, "claude", "s4"); err != nil {
		t.Fatal(err)
	}
	// A session named like another's id: the id wins.
	report(t, b, "claude", "s5", "s1", bus.TierPush, now)
	send := func(to string) (bus.Message, error) {
		return b.Send(ctx, "bot", bus.SendInput{To: to, Content: "x"})
	}
	code := func(err error) string {
		if e, ok := bus.AsAddressError(err); ok {
			return e.Code
		}
		return ""
	}

	for to, want := range map[string]string{"claude/api": "s1", "claude/s3": "s3", "claude/web#s3": "s3", "claude/s1": "s1", "claude/s1#s5": "s5"} {
		m, err := send(to)
		if err != nil || m.To != "claude" || m.ToSession != want || len(m.OtherSessions) != 0 {
			t.Fatalf("%s: m = %+v, %v; want session %s", to, m, err, want)
		}
	}

	// A name two running sessions share goes to the most recently active,
	// and the sender hears about the other.
	m, err := send("claude/web")
	if err != nil || m.ToSession != "s2" {
		t.Fatalf("shared name: m = %+v, %v", m, err)
	}
	if len(m.OtherSessions) != 1 || m.OtherSessions[0].ID != "s3" || m.OtherSessions[0].Address != "claude/web#s3" || !strings.Contains(m.Note, "claude/web#s3") {
		t.Fatalf("shared name: others = %+v, note %q", m.OtherSessions, m.Note)
	}

	for to, want := range map[string]string{
		"claude/none":    bus.RecipientNotFound,
		"claude/api#s2":  bus.RecipientNotFound, // name and id don't match
		"claude/docs":    bus.RecipientSessionEnded,
		"claude/s4":      bus.RecipientSessionEnded,
		"claude/docs#s4": bus.RecipientSessionEnded,
	} {
		_, err := send(to)
		if code(err) != want || !errors.Is(err, bus.ErrNotFound) {
			t.Fatalf("%s: err = %v; want %s", to, err, want)
		}
		e, _ := bus.AsAddressError(err)
		if len(e.Live) != 4 || !strings.Contains(err.Error(), "claude/api#s1") {
			t.Fatalf("%s: running sessions = %+v in %v", to, e.Live, err)
		}
	}
}

// claude doesn't pick one of its sessions for a message addressed to claude
// alone: each is its own conversation, and a message in the wrong one
// interrupts it. The sender is told which sessions are running.
func TestAMessageForClaudeAloneNeedsASession(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	addAgent(t, st, "codex", nil)
	send := func(to string) (bus.Message, error) {
		return b.Send(ctx, "bot", bus.SendInput{To: to, Content: "x"})
	}

	_, err := send("claude")
	if e, ok := bus.AsAddressError(err); !ok || e.Code != bus.SessionRequired || !errors.Is(err, bus.ErrInvalid) || len(e.Live) != 0 {
		t.Fatalf("no sessions: err = %v", err)
	}

	now := time.Now()
	report(t, b, "claude", "s1", "api", bus.TierPush, now.Add(-time.Minute))
	report(t, b, "claude", "s2", "web", bus.TierPush, now)
	_, err = send("claude")
	e, ok := bus.AsAddressError(err)
	if !ok || e.Code != bus.SessionRequired || len(e.Live) != 2 || e.Live[0].Address != "claude/web#s2" {
		t.Fatalf("two sessions: err = %v", err)
	}
	if !strings.Contains(err.Error(), "claude/api#s1") || !strings.Contains(err.Error(), "claude/web#s2") {
		t.Fatalf("two sessions: err = %v", err)
	}
	if got := take(t, b, "claude", "s2"); len(got) != 0 {
		t.Fatalf("refused message was queued: %+v", got)
	}

	// A session the user chose takes them.
	if err := st.SetAgentConfig(ctx, "claude", "default_session", "api"); err != nil {
		t.Fatal(err)
	}
	report(t, b, "claude", "s3", "api", bus.TierPush, now.Add(-2*time.Minute))
	m, err := send("claude")
	if err != nil {
		t.Fatal(err)
	}
	if m.ToSession != "s1" {
		t.Fatalf("the message isn't pinned to the chosen session: %q", m.ToSession)
	}
	// The other running session with that name is named to the sender.
	if len(m.OtherSessions) != 1 || m.OtherSessions[0].Address != "claude/api#s3" || !strings.Contains(m.Note, "claude/api#s3") {
		t.Fatalf("others = %+v, note %q", m.OtherSessions, m.Note)
	}
	if got := take(t, b, "claude", "s2"); len(got) != 0 {
		t.Fatalf("the session that wasn't chosen got %+v", got)
	}
	if got := take(t, b, "claude", "s1"); len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("the chosen session got %+v", got)
	}
	// Not while it isn't running.
	for _, id := range []string{"s1", "s3"} {
		if err := b.EndSession(ctx, "claude", id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := send("claude"); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("chosen session closed: err = %v", err)
	}

	// Other agents still pick one, and claude can be told to.
	report(t, b, "codex", "c1", "repo", bus.TierPush, now)
	report(t, b, "codex", "c2", "repo2", bus.TierPush, now)
	if _, err := send("codex"); err != nil {
		t.Fatalf("codex: %v", err)
	}
	picksSession(t, st, "claude")
	if _, err := send("claude"); err != nil {
		t.Fatalf("claude with fallback on: %v", err)
	}
}

func TestClaimedMessagesComeBackUnlessConfirmed(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	claim := func(lease time.Duration) []bus.Message {
		msgs, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: "s1", Lease: lease})
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}
	m, _ := b.Send(ctx, "bot", bus.SendInput{To: "claude", Content: "x"})

	if got := claim(time.Millisecond); len(got) != 1 || got[0].Status != bus.StatusClaimed {
		t.Fatalf("first claim = %+v", got)
	}
	time.Sleep(5 * time.Millisecond)
	if got := claim(time.Minute); len(got) != 1 {
		t.Fatalf("an unconfirmed message should come back after its lease: %+v", got)
	}
	if got := claim(time.Minute); len(got) != 0 {
		t.Fatalf("a message under lease was taken twice: %+v", got)
	}
	if err := b.Nack(ctx, "claude", m.ID); err != nil {
		t.Fatal(err)
	}
	if got := claim(time.Minute); len(got) != 1 {
		t.Fatalf("a returned message should be available again: %+v", got)
	}
	if err := b.Ack(ctx, "claude", m.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetMessage(ctx, m.ID)
	if got.Status != bus.StatusDelivered {
		t.Fatalf("status = %q", got.Status)
	}
	if err := b.Nack(ctx, "claude", m.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetMessage(ctx, m.ID); got.Status != bus.StatusDelivered {
		t.Fatalf("a confirmed message went back to %q", got.Status)
	}
	// Answering records that too, and only the recipient's answer counts.
	if _, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: m.ID, Content: "still there?"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetMessage(ctx, m.ID); got.Status != bus.StatusDelivered {
		t.Fatalf("the sender's own follow-up made it %q", got.Status)
	}
	if _, err := b.Send(ctx, "claude", bus.SendInput{InReplyTo: m.ID, Content: "yes"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetMessage(ctx, m.ID); got.Status != bus.StatusReplied {
		t.Fatalf("status after answering = %q", got.Status)
	}
}

func TestLoopLimit(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "a", nil)
	addAgent(t, st, "b", nil)
	b.LoopLimit = 3
	for i := range 3 {
		if _, err := b.Send(ctx, "a", bus.SendInput{To: "b", Content: "x"}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if _, err := b.Send(ctx, "a", bus.SendInput{To: "b", Content: "x"}); !errors.Is(err, bus.ErrLoop) {
		t.Fatalf("err = %v, want ErrLoop", err)
	}
	if _, err := b.Send(ctx, "b", bus.SendInput{To: "a", Content: "x"}); err != nil {
		t.Fatalf("the other direction has its own count: %v", err)
	}
	b.LoopLimit = -1
	if _, err := b.Send(ctx, "a", bus.SendInput{To: "b", Content: "x"}); err != nil {
		t.Fatalf("limit off: %v", err)
	}
}

type fakeDeliverer struct {
	kind string
	err  error
	got  chan bus.Message
}

func (f *fakeDeliverer) Kind() string { return f.kind }
func (f *fakeDeliverer) Deliver(_ context.Context, _ bus.Agent, m bus.Message) error {
	f.got <- m
	return f.err
}

func waitStatus(t *testing.T, st interface {
	GetMessage(context.Context, string) (bus.Message, error)
}, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, _ := st.GetMessage(context.Background(), id)
		if m.Status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status = %q, want %q", m.Status, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSenderHearsWhenDeliveryGivesUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &fakeDeliverer{kind: "webhook", err: errors.New("HTTP 500"), got: make(chan bus.Message, 1)}
	b, st := newBus(t, d)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "down", map[string]string{"url": "http://x"})
	report(t, b, "alice", "s1", "api", bus.TierPush, time.Now())

	m, err := b.Send(ctx, "alice", bus.SendInput{To: "down", Content: "x", FromSession: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	// Seven failures already, so the next attempt is the last.
	for range 7 {
		if err := st.RecordFailure(ctx, m.ID, "HTTP 500", time.Time{}, false); err != nil {
			t.Fatal(err)
		}
	}
	go b.RunDelivery(ctx)
	// The notice is for the session that sent it.
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "alice", Session: "s1", Thread: m.ThreadID, Wait: 10 * time.Second})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	n := got[0]
	if n.From != bus.SystemSender || n.InReplyTo != m.ID || n.ToSession != "s1" || !strings.Contains(n.Content, "HTTP 500") {
		t.Fatalf("notice = %+v", n)
	}
	if _, err := b.Send(ctx, "alice", bus.SendInput{InReplyTo: n.ID, Content: "thanks"}); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("answering a notice: err = %v", err)
	}
}

func TestAcceptedWorkRunsAgainAfterRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	d := &fakeDeliverer{kind: "webhook", err: bus.ErrAccepted, got: make(chan bus.Message, 2)}
	b, st := newBus(t, d)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "slow", map[string]string{"url": "http://x"})
	m, err := b.Send(ctx, "alice", bus.SendInput{To: "slow", Content: "x"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { b.RunDelivery(ctx); close(done) }()
	<-d.got
	waitStatus(t, st, m.ID, bus.StatusClaimed)
	cancel()
	<-done

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go b.RunDelivery(ctx)
	select {
	case again := <-d.got:
		if again.ID != m.ID {
			t.Fatalf("redelivered %s", again.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("unfinished work wasn't picked up after the restart")
	}
	waitStatus(t, st, m.ID, bus.StatusClaimed)
	if err := b.Complete(ctx, "slow", m.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, st, m.ID, bus.StatusDelivered)
}

// A follow-up goes to the session that took the last message in the thread,
// even if it hasn't answered yet, and to the one that collected a held answer.
func TestThreadFollowUpsGoToTheSessionThatTookTheLastMessage(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	now := time.Now()
	report(t, b, "claude", "first", "first", bus.TierPush, now)

	m, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: "thr_t", Content: "start"})
	if err != nil || m.ToSession != "" {
		t.Fatalf("m = %+v, %v", m, err)
	}
	if got := take(t, b, "claude", "first"); len(got) != 1 {
		t.Fatalf("first got %+v", got)
	}
	report(t, b, "claude", "second", "second", bus.TierPush, now.Add(time.Second))
	f, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: "thr_t", Content: "more"})
	if err != nil || f.ToSession != "first" {
		t.Fatalf("follow-up = %+v, %v", f, err)
	}

	// first closes; second collects the follow-up by naming the thread, and
	// becomes the session in it.
	if err := b.EndSession(ctx, "claude", "first"); err != nil {
		t.Fatal(err)
	}
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: "second", Thread: "thr_t", Lease: time.Minute})
	if err != nil || len(got) != 1 {
		t.Fatalf("thread wait got %+v, %v", got, err)
	}
	g, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: "thr_t", Content: "and more"})
	if err != nil || g.ToSession != "second" {
		t.Fatalf("follow-up after collecting = %+v, %v", g, err)
	}
}

// A stand-in id reported before the real one moves everything pinned to it.
func TestReplacingAStandInMovesItsMessages(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	report(t, b, "claude", "proc-1", "api", bus.TierPush, time.Now())
	q, err := b.Send(ctx, "claude", bus.SendInput{To: "bot", Content: "question", FromSession: "proc-1"})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", Content: "for you"})
	if err != nil || direct.ToSession != "proc-1" {
		t.Fatalf("direct = %+v, %v", direct, err)
	}
	if err := b.ReportSession(ctx, "claude", "real", bus.SessionInput{Name: "api", Tier: bus.TierPush, Replaces: "proc-1"}); err != nil {
		t.Fatal(err)
	}
	a, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: q.ID, Content: "answer"})
	if err != nil || a.ToSession != "real" {
		t.Fatalf("answer = %+v, %v", a, err)
	}
	if got := take(t, b, "claude", "real"); len(got) != 2 {
		t.Fatalf("real got %+v", got)
	}
	agent, _ := st.GetAgent(ctx, "claude")
	if live, _ := b.Sessions(ctx, agent); len(live) != 1 || live[0].ID != "real" {
		t.Fatalf("live = %+v", live)
	}
	if err := b.ReportSession(ctx, "claude", "x", bus.SessionInput{Replaces: "bad id"}); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("bad replaces: err = %v", err)
	}
}

// Another bridge can hand mail over to a running session, but only the
// session's own report can open it again.
func TestMailIsHandedOverOnlyToASessionThatStillRuns(t *testing.T) {
	ctx := context.Background()
	for _, ends := range []string{"", "closed", "silent"} {
		t.Run("root "+ends, func(t *testing.T) {
			b, st := newBus(t)
			now := time.Now()
			b.Now = func() time.Time { return now }
			addAgent(t, st, "bot", nil)
			addAgent(t, st, "codex", nil)
			report(t, b, "codex", "root", "desk", bus.TierPush, now)
			if ends == "silent" {
				now = now.Add(bus.SessionTTL + time.Second)
			}
			report(t, b, "codex", "proc-1", "helper", bus.TierPull, now)
			m, err := b.Send(ctx, "bot", bus.SendInput{To: "codex/proc-1", Content: "early"})
			if err != nil {
				t.Fatal(err)
			}
			if ends == "closed" {
				if err := b.EndSession(ctx, "codex", "root"); err != nil {
					t.Fatal(err)
				}
			}
			for _, same := range []string{"", "root"} { // nothing to move, so nothing would say whether it runs
				if err := b.ReportSession(ctx, "codex", "root", bus.SessionInput{Replaces: same, IfRunning: true}); !errors.Is(err, bus.ErrInvalid) {
					t.Fatalf("replaces %q: %v", same, err)
				}
			}
			before, _ := st.GetSession(ctx, "codex", "root")
			err = b.ReportSession(ctx, "codex", "root", bus.SessionInput{Name: "stale", Replaces: "proc-1", IfRunning: true})
			after, _ := st.GetSession(ctx, "codex", "root")
			if after != before {
				t.Fatalf("the root's session changed:\n%+v\n%+v", before, after)
			}
			got, _ := st.GetMessage(ctx, m.ID)
			helper, _ := st.GetSession(ctx, "codex", "proc-1")
			if ends == "" {
				if err != nil || got.ToSession != "root" || helper.Live(now) {
					t.Fatalf("%v, mail for %s, helper live %v", err, got.ToSession, helper.Live(now))
				}
				return
			}
			if refused, ok := bus.AsAddressError(err); !ok || refused.Code != bus.RecipientSessionEnded || got.ToSession != "proc-1" || !helper.Live(now) {
				t.Fatalf("%v, mail for %s, helper live %v", err, got.ToSession, helper.Live(now))
			}
			if err := b.ReportSession(ctx, "codex", "root", bus.SessionInput{Name: "desk", Replaces: "proc-1"}); err != nil {
				t.Fatal(err)
			}
			if after, _ = st.GetSession(ctx, "codex", "root"); !after.Live(now) {
				t.Fatal("a session can't come back with its own report")
			}
		})
	}
}

// A session that took a message and gave it back hasn't taken part.
func TestAMessageGivenBackDoesntMakeASessionPartOfTheThread(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	picksSession(t, st, "claude")
	now := time.Now()
	report(t, b, "claude", "first", "first", bus.TierPush, now)
	m, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: "thr_n", Content: "start"})
	if err != nil {
		t.Fatal(err)
	}
	if got := take(t, b, "claude", "first"); len(got) != 1 {
		t.Fatalf("first got %+v", got)
	}
	if err := b.Nack(ctx, "claude", m.ID); err != nil {
		t.Fatal(err)
	}
	f, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", ThreadID: "thr_n", Content: "more"})
	if err != nil || f.ToSession != "" {
		t.Fatalf("follow-up = %+v, %v", f, err)
	}
}

// A session's address carries its whole id: a shortened one could later
// reach another session with the same name.
func TestAnAddressReachesOnlyItsSession(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "proc-1234", "api", bus.TierPush, now.Add(-2*time.Minute))
	report(t, b, "claude", "proc-12345", "api", bus.TierPush, now)
	report(t, b, "claude", "proc-12399", "api", bus.TierPush, now.Add(-time.Minute))
	report(t, b, "claude", "proc-777", "web", bus.TierPush, now)
	report(t, b, "claude", "proc-5551", "api", bus.TierPush, now.Add(-3*time.Minute))
	report(t, b, "claude", "proc-5559", "api", bus.TierPush, now.Add(-3*time.Minute))
	for _, id := range []string{"proc-1234", "proc-5551"} {
		if err := b.EndSession(ctx, "claude", id); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(to, code string) {
		t.Helper()
		_, err := b.Send(ctx, "bot", bus.SendInput{To: to, Content: "x"})
		if e, ok := bus.AsAddressError(err); !ok || e.Code != code {
			t.Fatalf("send to %s: err = %v, want %s", to, err, code)
		}
	}
	// A stopped session's whole id is never taken for the start of another's.
	refused("claude/api#proc-1234", bus.RecipientSessionEnded)
	refused("claude/proc-1234", bus.RecipientSessionEnded)
	// The start of ids of a running session and a stopped one could mean either.
	refused("claude/api#proc-123", bus.RecipientAmbiguous)
	refused("claude/api#proc-555", bus.RecipientAmbiguous)
	// A whole id under another session's name.
	refused("claude/web#proc-12345", bus.RecipientNotFound)
	for _, id := range []string{"proc-12345", "proc-5559"} {
		if got := take(t, b, "claude", id); len(got) != 0 {
			t.Fatalf("%s wasn't addressed but got %+v", id, got)
		}
	}
	a, _ := st.GetAgent(ctx, "claude")
	live, err := b.Sessions(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	var addr string
	for _, s := range live {
		if s.ID == "proc-12345" {
			addr = s.Address
		}
	}
	if addr != "claude/api#proc-12345" {
		t.Fatalf("address = %q", addr)
	}
	if err := b.EndSession(ctx, "claude", "proc-12345"); err != nil {
		t.Fatal(err)
	}
	_, err = b.Send(ctx, "bot", bus.SendInput{To: addr, Content: "x"})
	if e, ok := bus.AsAddressError(err); !ok || e.Code != bus.RecipientSessionEnded {
		t.Fatalf("send to the closed session's address: err = %v", err)
	}
}

// An id is remembered after the session stops being listed, so a message for
// it is refused rather than given to a session named like it.
func TestAnOldIdIsNotTakenForAName(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	old := time.Now().Add(-48 * time.Hour)
	if err := st.UpsertSession(ctx, bus.Session{Agent: "claude", ID: "s1", Name: "first", Tier: bus.TierPush, ActiveAt: old, LastSeen: old}); err != nil {
		t.Fatal(err)
	}
	report(t, b, "claude", "s2", "s1", bus.TierPush, time.Now())
	_, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/s1", Content: "x"})
	if e, ok := bus.AsAddressError(err); !ok || e.Code != bus.RecipientSessionEnded {
		t.Fatalf("err = %v", err)
	}
}

// A receiver that isn't a session, such as `birdie inbox`, never takes mail
// for a running session; on a thread it names, it may take mail for one that
// has gone.
func TestAReceiverThatIsntASessionLeavesSessionsMailAlone(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "s1", "api", bus.TierPush, now)
	report(t, b, "claude", "s2", "gone", bus.TierPush, now)
	pinned, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", Content: "for api"})
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/gone", Content: "for gone"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EndSession(ctx, "claude", "s2"); err != nil {
		t.Fatal(err)
	}
	none := func(in bus.ReceiveInput) {
		t.Helper()
		got, err := b.ReceiveFor(ctx, in)
		if err != nil || len(got) != 0 {
			t.Fatalf("%+v took %+v, %v", in, got, err)
		}
	}
	none(bus.ReceiveInput{Agent: "claude"})
	none(bus.ReceiveInput{Agent: "claude", Thread: pinned.ThreadID})
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Thread: orphan.ThreadID})
	if err != nil || len(got) != 1 || got[0].ID != orphan.ID {
		t.Fatalf("thread of the closed session: %+v, %v", got, err)
	}
	if got := take(t, b, "claude", "s1"); len(got) != 1 || got[0].ID != pinned.ID {
		t.Fatalf("api got %+v", got)
	}
}

// claude asking from outside a session (`birdie send`) still gets its answer:
// it waits for whoever waits on the thread, and no session is picked for it.
func TestAnAnswerToClaudeOutsideASessionWaitsOnItsThread(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	addAgent(t, st, "codex", nil)
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	q, err := b.Send(ctx, "claude", bus.SendInput{To: "bot", Content: "question"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: q.ID, Content: "answer"})
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if got := take(t, b, "claude", "s1"); len(got) != 0 {
		t.Fatalf("a session that didn't ask got %+v", got)
	}
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Thread: q.ThreadID})
	if err != nil || len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("waiting on the thread: %+v, %v", got, err)
	}
	// A new conversation still needs a session.
	if _, err := b.Send(ctx, "bot", bus.SendInput{To: "claude", Content: "new"}); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("new conversation: err = %v", err)
	}
	// So does bringing claude into a conversation it isn't in.
	other, err := b.Send(ctx, "bot", bus.SendInput{To: "codex", Content: "between bot and codex"})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []bus.SendInput{
		{To: "claude", ThreadID: other.ThreadID, Content: "joining"},
		{To: "claude", InReplyTo: other.ID, Content: "joining"},
	} {
		_, err := b.Send(ctx, "bot", in)
		if e, ok := bus.AsAddressError(err); !ok || e.Code != bus.SessionRequired {
			t.Fatalf("%+v: err = %v", in, err)
		}
	}
}

// A message for a session that closes before taking it is held for it, and
// its sender is told; if the session doesn't come back in time, it expires
// and the sender is told again. No other session gets it.
func TestHeldMessagesExpireAndTheSenderIsTold(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, st := newBus(t)
	b.HeldGrace = -1
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "s1", "api", bus.TierPush, now)
	report(t, b, "claude", "s2", "web", bus.TierPush, now)
	m, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", Content: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Held != "" {
		t.Fatalf("held while running: %q", m.Held)
	}
	if err := b.EndSession(ctx, "claude", "s1"); err != nil {
		t.Fatal(err)
	}
	notice := func(kind string) bus.Message {
		t.Helper()
		got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot", Thread: m.ThreadID, Wait: 10 * time.Second})
		if err != nil || len(got) != 1 {
			t.Fatalf("%s notice: %+v, %v", kind, got, err)
		}
		n := got[0]
		if n.From != bus.SystemSender || n.InReplyTo != m.ID || n.Meta["notice"] != kind || !strings.Contains(n.Content, bus.RecipientSessionEnded) {
			t.Fatalf("%s notice = %+v", kind, n)
		}
		return n
	}
	notice("held")
	if got := take(t, b, "claude", "s2"); len(got) != 0 {
		t.Fatalf("another session got %+v", got)
	}
	waiting, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/web", Content: "for a running session"})
	if err != nil {
		t.Fatal(err)
	}

	b.HoldFor = time.Millisecond
	b.QuietFor = -1
	time.Sleep(5 * time.Millisecond)
	go b.RunDelivery(ctx)
	if n := notice("expired"); !strings.Contains(n.Content, "expired") {
		t.Fatalf("expired notice = %q", n.Content)
	}
	got, err := st.GetMessage(ctx, m.ID)
	if err != nil || got.Status != bus.StatusExpired {
		t.Fatalf("status %s, %v", got.Status, err)
	}
	// One for a running session waits however old it is.
	if got, err := st.GetMessage(ctx, waiting.ID); err != nil || got.Status != bus.StatusQueued {
		t.Fatalf("message for a running session: status %s, %v", got.Status, err)
	}
	// Coming back too late, the session doesn't get it.
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	if got := take(t, b, "claude", "s1"); len(got) != 0 {
		t.Fatalf("expired message taken: %+v", got)
	}
}

// A restart worries nobody: the sender hears only when the session stays away,
// except of a p0 or a message with a deadline.
func TestASenderHearsOnlyOfASessionThatStaysAway(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    bus.SendInput
		grace time.Duration
		back  bool
		want  int
	}{
		{"back in time", bus.SendInput{Priority: "p1"}, 100 * time.Millisecond, true, 0},
		{"still in time", bus.SendInput{Priority: "p1"}, time.Minute, false, 0},
		{"stays away", bus.SendInput{Priority: "p1"}, 100 * time.Millisecond, false, 1},
		{"p0", bus.SendInput{Priority: "p0"}, time.Minute, false, 1},
		{"deadline", bus.SendInput{Priority: "p1", ProceedAt: time.Now().Add(time.Hour).Format(time.RFC3339)}, time.Minute, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b, st := newBus(t)
			b.HeldGrace = tc.grace
			addAgent(t, st, "bot", nil)
			addAgent(t, st, "claude", nil)
			report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
			tc.in.To, tc.in.Content = "claude/api", "x"
			if _, err := b.Send(ctx, "bot", tc.in); err != nil {
				t.Fatal(err)
			}
			if err := b.EndSession(ctx, "claude", "s1"); err != nil {
				t.Fatal(err)
			}
			if tc.back {
				report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
			}
			if tc.grace < time.Second {
				time.Sleep(3 * tc.grace)
				// Any end of a session looks again, as the sweep does.
				report(t, b, "claude", "s2", "web", bus.TierPush, time.Now())
				if err := b.EndSession(ctx, "claude", "s2"); err != nil {
					t.Fatal(err)
				}
			}
			got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot"})
			if err != nil || len(got) != tc.want {
				t.Fatalf("notices: %+v, %v", got, err)
			}
			if tc.want == 1 && (!strings.HasPrefix(got[0].Content, "Not lost: your message ") || !strings.Contains(got[0].Content, "away since "+time.Now().Format("15:"))) {
				t.Errorf("notice = %q", got[0].Content)
			}
		})
	}
}

// hourEarlierOnTheWall is t with its monotonic reading left as it is.
func hourEarlierOnTheWall(t *testing.T, now time.Time) time.Time {
	t.Helper()
	const seconds = 30 // of the wall field, which starts with the monotonic flag
	early := now
	*(*uint64)(unsafe.Pointer(&early)) -= 3600 << seconds
	if now.Sub(early) != 0 || now.Round(0).Sub(early.Round(0)) != time.Hour {
		t.Fatalf("time.Time is built differently now: %v, %v", now.Sub(early), now.Round(0).Sub(early.Round(0)))
	}
	return early
}

// A machine that sleeps for the night doesn't use up the time a session has to come back.
func TestSleepDoesNotCountAsBeingAway(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	b.HeldGrace = 400 * time.Millisecond
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	if _, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", Content: "x", Priority: "p1"}); err != nil {
		t.Fatal(err)
	}
	end := func(id string) {
		t.Helper()
		report(t, b, "claude", id, id, bus.TierPush, time.Now())
		if err := b.EndSession(ctx, "claude", id); err != nil {
			t.Fatal(err)
		}
	}
	told := func() int {
		t.Helper()
		got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot"})
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if err := b.EndSession(ctx, "claude", "s1"); err != nil {
		t.Fatal(err)
	}
	// In a real sleep of a Mac only the clock on the wall goes on.
	woke := time.Now()
	asleep := hourEarlierOnTheWall(t, woke)
	if err := st.EndSession(ctx, "claude", "s1", asleep); err != nil {
		t.Fatal(err)
	}
	b.Woke(asleep, woke)
	end("s2")
	if n := told(); n != 0 {
		t.Fatalf("%d notices right after waking", n)
	}
	time.Sleep(600 * time.Millisecond)
	end("s3")
	if n := told(); n != 1 {
		t.Fatalf("%d notices once it stayed away", n)
	}
}

// Back in time, the session gets what was held for it; a send while it is
// closed says so.
func TestAHeldMessageReachesItsSessionWhenItComesBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, st := newBus(t)
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	q, err := b.Send(ctx, "claude", bus.SendInput{To: "bot", Content: "question", FromSession: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EndSession(ctx, "claude", "s1"); err != nil {
		t.Fatal(err)
	}
	a, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: q.ID, Content: "answer"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Held != bus.RecipientSessionEnded || !strings.Contains(a.Note, "7 days") {
		t.Fatalf("held = %q, note %q", a.Held, a.Note)
	}
	// The sender was told when it sent; no notice says it again.
	if err := b.EndSession(ctx, "claude", "s1"); err != nil { // looks for held messages
		t.Fatal(err)
	}
	if got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot", Thread: q.ThreadID}); err != nil || len(got) != 0 {
		t.Fatalf("notice after a send that said it is held: %+v, %v", got, err)
	}
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	if got := take(t, b, "claude", "s1"); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("back in time: %+v", got)
	}
}

// notices returns what bot gets on thread, waiting until it has got a notice
// of kind.
func notices(t *testing.T, b *bus.Bus, thread, kind string) []bus.Message {
	t.Helper()
	var all []bus.Message
	for range 3 {
		got, err := b.ReceiveFor(context.Background(), bus.ReceiveInput{Agent: "bot", Thread: thread, Wait: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, got...)
		for _, n := range got {
			if n.Meta["notice"] == kind {
				return all
			}
		}
	}
	t.Fatalf("no %s notice in %+v", kind, all)
	return nil
}

// Every held message is named, once, however many share a thread and however
// often its session is closed.
func TestEveryHeldMessageIsNamedOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, st := newBus(t)
	b.HeldGrace = -1
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	first, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", Content: "one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", ThreadID: first.ThreadID, Content: "two"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.EndSession(ctx, "claude", "s1"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	both := first.ID + "," + second.ID
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot", Thread: first.ThreadID})
	if err != nil || len(got) != 1 || got[0].Meta["notice"] != "held" || got[0].Meta["messages"] != both ||
		!strings.Contains(got[0].Content, first.ID) || !strings.Contains(got[0].Content, second.ID) {
		t.Fatalf("held notices: %+v, %v", got, err)
	}

	b.HoldFor, b.QuietFor = time.Millisecond, -1
	time.Sleep(5 * time.Millisecond)
	run, stop := context.WithCancel(ctx)
	go b.RunDelivery(run)
	if got := notices(t, b, first.ThreadID, "expired"); len(got) != 1 || got[0].Meta["messages"] != both {
		t.Fatalf("expired notices: %+v", got)
	}
	stop()

	// The session comes back, takes a third message too late, and closes
	// again: the third is named on its own, though the thread has notices.
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	third, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", ThreadID: first.ThreadID, Content: "three"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EndSession(ctx, "claude", "s1"); err != nil {
		t.Fatal(err)
	}
	if got := notices(t, b, first.ThreadID, "held"); len(got) != 1 || got[0].Meta["messages"] != third.ID {
		t.Fatalf("held again: %+v", got)
	}
	again := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil))) // a fresh sweep
	again.HoldFor, again.QuietFor = time.Millisecond, -1
	time.Sleep(5 * time.Millisecond)
	go again.RunDelivery(ctx)
	if got := notices(t, again, first.ThreadID, "expired"); len(got) != 1 || got[0].Meta["messages"] != third.ID {
		t.Fatalf("expired again: %+v", got)
	}
}

// After a restart or a sleep, nothing is taken as stopped, or expired, until
// the running sessions have had time to report.
func TestNothingExpiresBeforeSessionsReport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	stale, old := now.Add(-10*time.Minute), now.Add(-10*24*time.Hour) // the daemon was down
	msgs := map[string]bus.Message{}
	for _, id := range []string{"s1", "s2", "s3"} {
		if err := st.UpsertSession(ctx, bus.Session{Agent: "claude", ID: id, Name: id, Tier: bus.TierPush, ActiveAt: stale, LastSeen: stale}); err != nil {
			t.Fatal(err)
		}
		m := bus.Message{ID: "msg_" + id, ThreadID: "thr_" + id, From: "bot", To: "claude", ToSession: id, Content: "x", Status: bus.StatusQueued, CreatedAt: old}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		msgs[id] = m
	}
	b := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.HoldFor, b.QuietFor = 5*time.Minute, 300*time.Millisecond // held since they stopped, 10 minutes ago
	// s3's message is out with a session, under a lease.
	if got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: "s3", Lease: time.Hour}); err != nil || len(got) != 1 {
		t.Fatalf("lease: %+v, %v", got, err)
	}
	go b.RunDelivery(ctx)
	time.Sleep(100 * time.Millisecond)
	status := func(id string) string {
		got, err := st.GetMessage(ctx, msgs[id].ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Status
	}
	if status("s1") != bus.StatusQueued || status("s2") != bus.StatusQueued {
		t.Fatal("expired while listening")
	}
	report(t, b, "claude", "s1", "s1", bus.TierPush, time.Now())
	// s2 never reports: once the bus has listened, its message expires.
	if got := notices(t, b, "thr_s2", "expired"); len(got) != 1 {
		t.Fatalf("s2: %+v", got)
	}
	if status("s1") != bus.StatusQueued {
		t.Fatalf("message for a session that reported: %s", status("s1"))
	}
	if status("s3") != bus.StatusClaimed {
		t.Fatalf("message under a lease: %s", status("s3"))
	}
}

// A message given back by a session that closed while it held it (a /clear
// with a batch out) is held, and its sender is told.
func TestAMessageGivenBackAfterItsSessionClosedIsHeld(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	b.HeldGrace = -1
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	report(t, b, "claude", "s1", "api", bus.TierPush, time.Now())
	m, err := b.Send(ctx, "bot", bus.SendInput{To: "claude/api", Content: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if got := take(t, b, "claude", "s1"); len(got) != 1 {
		t.Fatalf("take: %+v", got)
	}
	if err := b.EndSession(ctx, "claude", "s1"); err != nil {
		t.Fatal(err)
	}
	if got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot", Thread: m.ThreadID}); err != nil || len(got) != 0 {
		t.Fatalf("notice while the session held it: %+v, %v", got, err)
	}
	if err := b.Nack(ctx, "claude", m.ID); err != nil {
		t.Fatal(err)
	}
	got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot", Thread: m.ThreadID})
	if err != nil || len(got) != 1 || got[0].Meta["notice"] != "held" || got[0].Meta["messages"] != m.ID {
		t.Fatalf("after it was given back: %+v, %v", got, err)
	}
}

// While the bus listens after a start, a send to a session that hasn't
// reported yet isn't called held; one to a session that closed is. A close
// tells senders only about sessions that closed; the sweep, once the bus has
// listened, also about sessions that went silent.
func TestASendWhileListeningDoesntCallASessionStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	addAgent(t, st, "bot", nil)
	addAgent(t, st, "claude", nil)
	stale := time.Now().Add(-10 * time.Minute)
	for _, id := range []string{"s1", "s2"} {
		if err := st.UpsertSession(ctx, bus.Session{Agent: "claude", ID: id, Name: id, Tier: bus.TierPush, ActiveAt: stale, LastSeen: stale}); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertMessage(ctx, bus.Message{ID: "msg_q" + id, ThreadID: "thr_" + id, From: "claude", FromSession: id, To: "bot", Content: "question", Status: bus.StatusDelivered, CreatedAt: stale}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EndSession(ctx, "claude", "s2", stale); err != nil {
		t.Fatal(err)
	}
	b := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil))) // listening for SessionTTL
	b.HeldGrace = -1
	silent, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: "msg_qs1", Content: "answer"})
	if err != nil || silent.Held != "" {
		t.Fatalf("to a session that hasn't reported yet: held %q, %v", silent.Held, err)
	}
	closed, err := b.Send(ctx, "bot", bus.SendInput{InReplyTo: "msg_qs2", Content: "answer"})
	if err != nil || closed.Held != bus.RecipientSessionEnded {
		t.Fatalf("to a closed session: held %q, %v", closed.Held, err)
	}
	none := func(when string) {
		t.Helper()
		for _, thread := range []string{"thr_s1", "thr_s2"} {
			if got, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bot", Thread: thread}); err != nil || len(got) != 0 {
				t.Fatalf("%s: notice on %s: %+v, %v", when, thread, got, err)
			}
		}
	}
	report(t, b, "claude", "s3", "other", bus.TierPush, time.Now())
	if err := b.EndSession(ctx, "claude", "s3"); err != nil {
		t.Fatal(err)
	}
	none("a close while listening")
	b.QuietFor = -1
	if err := b.EndSession(ctx, "claude", "s3"); err != nil {
		t.Fatal(err)
	}
	none("a close")
	go b.RunDelivery(ctx)
	got := notices(t, b, "thr_s1", "held")
	if len(got) != 1 || got[0].Meta["messages"] != silent.ID {
		t.Fatalf("sweep: %+v", got)
	}
}

// Slow delivery isn't taken for a sleep; a sleep while delivering or
// waiting is.
func TestASleepIsToldFromSlowDelivery(t *testing.T) {
	for _, c := range []struct {
		name       string
		wall, mono time.Duration
		waiting    bool
		want       bool
	}{
		{"slow delivery", time.Minute, time.Minute, false, false},
		{"slept while delivering", time.Minute, 5 * time.Second, false, true},
		{"slept while waiting", time.Hour, 5 * time.Second, true, true},
		{"a long wait, however the clocks agree", time.Minute, time.Minute, true, true},
		{"a tick", 5 * time.Second, 5 * time.Second, true, false},
	} {
		if got := bus.Asleep(c.wall, c.mono, c.waiting); got != c.want {
			t.Errorf("%s: asleep = %v", c.name, got)
		}
	}
}

func TestTheOverrideNoteTellsSameNamedSessionsApart(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "eva", nil)
	addAgent(t, st, "claude", nil)
	now := time.Now()
	report(t, b, "claude", "asker", "desk", bus.TierPush, now.Add(-time.Minute))
	report(t, b, "claude", "other", "desk", bus.TierPush, now)
	parent, err := b.Send(ctx, "claude", bus.SendInput{To: "eva", Content: "question", FromSession: "asker"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Send(ctx, "eva", bus.SendInput{To: "claude/desk", InReplyTo: parent.ID, Content: "answer"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ToSession != "asker" {
		t.Fatalf("answer went to %q, want the asker", got.ToSession)
	}
	if !strings.Contains(got.Note, "(Claude Code · desk asker), not Claude Code · desk other.") {
		t.Fatalf("note doesn't tell the two desks apart: %q", got.Note)
	}
}
