package bus_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestAckUnansweredTellsEachSenderOnce(t *testing.T) {
	ctx := context.Background()
	b, st := newBus(t)
	addAgent(t, st, "alice", nil)
	addAgent(t, st, "bob", nil)
	first, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Content: "one", Priority: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	// Same thread: a notice about one message must not hide the other's.
	second, err := b.Send(ctx, "alice", bus.SendInput{To: "bob", Content: "two", Priority: "p3", ThreadID: first.ThreadID})
	if err != nil {
		t.Fatal(err)
	}
	claimed := func(id string) {
		t.Helper()
		if err := st.MarkClaimed(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	claimed(first.ID)
	claimed(second.ID)
	if err := b.AckUnanswered(ctx, "bob", first.ID, "no such reason"); !errors.Is(err, bus.ErrInvalid) {
		t.Fatalf("an unknown reason gave %v", err)
	}
	for _, id := range []string{first.ID, first.ID, second.ID} { // a repeated call tells nobody again
		if err := b.AckUnanswered(ctx, "bob", id, "cut_off"); err != nil {
			t.Fatal(err)
		}
	}
	told := map[string]string{}
	thread, err := b.Thread(ctx, first.ThreadID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range thread {
		if m.From != bus.SystemSender {
			if m.Status != bus.StatusDelivered {
				t.Errorf("%s is %s", m.ID, m.Status)
			}
			continue
		}
		if _, ok := told[m.InReplyTo]; ok || !strings.Contains(m.Content, m.InReplyTo) {
			t.Errorf("notice %+v", m)
		}
		told[m.InReplyTo] = m.Priority
	}
	if len(told) != 2 || told[first.ID] != "" || told[second.ID] != "p3" {
		t.Errorf("told %v, want an unranked notice for the p1 and a p3 one for the p3", told)
	}
}
