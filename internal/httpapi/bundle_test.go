package httpapi_test

import (
	"encoding/json"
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

// The whole way as the agents see it: two of them write to a lead whose chat
// the owner tagged, which reads and answers both at once; then comes a p0.
func TestATaggedLeadGetsTwoSendersLettersInOneDelivery(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().Truncate(time.Minute)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, quiet)
	b.Now = func() time.Time { return now }
	srv := httptest.NewServer(httpapi.New(b, quiet))
	t.Cleanup(srv.Close)
	var chats []*client.Client
	later := func(d time.Duration) {
		t.Helper()
		now = now.Add(d)
		for _, c := range chats { // they are still open, and at work
			if _, err := c.ReportSession(ctx, c.Session(), bus.SessionInput{Tier: bus.TierPush, ActiveAt: now}); err != nil {
				t.Fatal(err)
			}
		}
	}
	open := func(agent, session string) *client.Client {
		t.Helper()
		if err := st.CreateAgent(ctx, bus.Agent{Name: agent, TokenHash: bus.HashToken(agent + "-tok"), Delivery: bus.DeliveryPull, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		c := client.New(srv.URL, agent+"-tok")
		c.SetSession(session)
		chats = append(chats, c)
		later(0)
		return c
	}
	alice, carol, bob := open("alice", "a1"), open("carol", "c1"), open("bob", "desk")
	agents := func() string {
		t.Helper()
		list, err := alice.Agents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := json.Marshal(list)
		return string(text)
	}
	before := agents()
	if err := st.SetState(ctx, bus.BundleKey, "bob#desk=10m"); err != nil {
		t.Fatal(err)
	}
	if after := agents(); after != before {
		t.Errorf("the list of agents shows the tag:\n%s\nbefore:\n%s", after, before)
	}

	send := func(c *client.Client, in bus.SendInput) bus.Message {
		t.Helper()
		m, err := c.Send(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	deliver := func(want ...bus.Message) {
		t.Helper()
		got, err := bob.PushInboxAt(ctx, 0, bus.Boundary)
		if err != nil || len(got) != len(want) {
			t.Fatalf("got %d letters, %v; want %d: %+v", len(got), err, len(want), got)
		}
		for i, m := range got {
			if m.ID != want[i].ID || m.FromSession == "" {
				t.Errorf("letter %d is %+v, want %s", i, m, want[i].ID)
			}
			if err := bob.Ack(ctx, m.ID, m.LeaseUntil); err != nil {
				t.Fatal(err)
			}
		}
	}
	urgent := func(want int) {
		t.Helper()
		if n, _, err := bob.Urgent(ctx); err != nil || n != want {
			t.Errorf("%d urgent, %v; want %d", n, err, want)
		}
	}

	deliver()
	one := send(alice, bus.SendInput{To: "bob/desk", Content: "Which port?", Priority: "p1"})
	if want := "takes its letters together, about " + now.Add(10*time.Minute).Local().Format("15:04"); !strings.Contains(one.Note, want) {
		t.Errorf("the note is %q, want %q", one.Note, want)
	}
	later(time.Minute)
	deliver()
	two := send(carol, bus.SendInput{To: "bob/desk", Content: "Which host?", Priority: "p1"})
	urgent(0)
	later(9 * time.Minute)
	urgent(2)
	deliver(one, two)
	for _, c := range []struct {
		who    *client.Client
		letter bus.Message
	}{{alice, one}, {carol, two}} {
		answer := send(bob, bus.SendInput{To: c.letter.From, Content: "that one", InReplyTo: c.letter.ID})
		later(time.Second)
		if got, err := c.who.Inbox(ctx, c.letter.ThreadID, 0); err != nil || len(got) != 1 || got[0].ID != answer.ID {
			t.Errorf("the answer to %s: %+v, %v", c.letter.ID, got, err)
		}
	}

	three := send(alice, bus.SendInput{To: "bob/desk", Content: "Which user?", Priority: "p1"})
	later(time.Minute)
	deliver()
	stop := send(carol, bus.SendInput{To: "bob/desk", Content: "Stop: the disk is full", Priority: "p0"})
	later(bus.Coalesce)
	deliver(stop, three)
	deliver()
}
