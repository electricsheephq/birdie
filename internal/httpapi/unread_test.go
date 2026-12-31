package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/httpapi"
	"birdie/internal/store"
)

// The whole use case as the agents see it: alice writes to a box that nobody
// has read since yesterday, and carol writes the first letter to another.
func TestAgentsHearOverHTTPThatNobodyReads(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().Truncate(time.Millisecond)
	// start runs a daemon, whose check comes at once.
	start := func() (func(agent, session string) *client.Client, func()) {
		quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
		b := bus.New(st, quiet)
		b.Now = func() time.Time { return now }
		b.QuietFor = -1
		srv := httptest.NewServer(httpapi.New(b, quiet))
		run, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); b.RunDelivery(run) }()
		return func(agent, session string) *client.Client {
			c := client.New(srv.URL, agent+"-tok")
			c.SetSession(session)
			if _, err := c.ReportSession(ctx, session, bus.SessionInput{Name: "desk"}); err != nil {
				t.Fatal(err)
			}
			return c
		}, func() { cancel(); <-done; srv.Close() }
	}
	for _, name := range []string{"alice", "carol", "dave", "codex", "bob"} {
		if err := st.CreateAgent(ctx, bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"), Delivery: bus.DeliveryPull, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(c *client.Client, to, content string) bus.Message {
		t.Helper()
		m, err := c.Send(ctx, bus.SendInput{To: to, Content: content})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	open, stop := start()
	since := now
	for _, box := range []string{"codex", "bob/b1"} {
		open("bob", "b1")
		send(open("dave", "d1"), box, "one")
		send(open("dave", "d1"), box, "two")
	}
	stop()
	now = now.Add(24 * time.Hour)
	open, stop = start()
	open("bob", "b1")
	for _, box := range []string{"codex", "bob/b1"} {
		m := send(open("alice", "a1"), box, "hello")
		if !strings.HasPrefix(m.Note, "2 letters already wait there, the oldest since "+since.Local().Format("Jan 2 15:04")+"; none was ever taken there. Yours is stored and waits too. queued") || m.Cost != "waits" {
			t.Errorf("%s: the note (%s) is %q", box, m.Cost, m.Note)
		}
	}
	open("dave", "d1")
	first := send(open("carol", "c1"), "dave/d1", "the first letter")
	if strings.Contains(first.Note, "already wait") {
		t.Errorf("the first letter: %q", first.Note)
	}
	stop()

	for i, want := range []int{0, 1, 0} {
		now = now.Add(40 * time.Minute)
		// The sessions report before the check of the new daemon.
		for agent, id := range map[string]string{"alice": "a1", "carol": "c1", "dave": "d1", "bob": "b1"} {
			if err := st.UpsertSession(ctx, bus.Session{Agent: agent, ID: id, Name: "desk", Tier: bus.TierPull, ActiveAt: now, LastSeen: now}); err != nil {
				t.Fatal(err)
			}
		}
		open, stop = start()
		got, err := open("carol", "c1").Inbox(ctx, "", time.Duration(1+want)*time.Second)
		if err != nil || len(got) != want {
			t.Fatalf("check %d: carol got %+v, %v", i, got, err)
		}
		for _, n := range got {
			if n.From != bus.SystemSender || n.Priority != "p3" || n.ThreadID != first.ThreadID || n.Meta["notice"] != "unread" ||
				!strings.HasPrefix(n.Content, "Nobody has taken your letter "+first.ID+" to dave/desk#d1 yet.") || !strings.HasSuffix(n.Content, "No reply or resend needed.") {
				t.Errorf("carol got %+v", n)
			}
			if err := open("carol", "c1").Ack(ctx, n.ID, n.LeaseUntil); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := open("alice", "a1").Inbox(ctx, "", 0); err != nil || len(got) != 0 {
			t.Errorf("check %d: alice, who knew, got %+v, %v", i, got, err)
		}
		stop()
	}
}
