package bus_test

import (
	"fmt"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestADeadlineMessageIsNeverFoldedOrCapped(t *testing.T) {
	proceed := time.Date(2030, 7, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	msgs := []bus.Message{{ID: "lead", ThreadID: "t", From: "peer", Priority: "p1", Content: "ready"}}
	for i := range 12 {
		meta := map[string]string{"kind": "fyi"}
		if i == 0 {
			meta["proceed_at"] = proceed
		}
		msgs = append(msgs, bus.Message{ID: fmt.Sprintf("fyi-%d", i), ThreadID: "t", From: "peer", Priority: "p3",
			Content: "update", Meta: meta})
	}
	msgs = append(msgs,
		bus.Message{ID: "status-deadline", ThreadID: "u", From: "peer", Priority: "p3", Content: "running",
			Meta: map[string]string{"kind": "status", "state": "running", "proceed_at": proceed}},
		bus.Message{ID: "status-plain", ThreadID: "u", From: "peer", Priority: "p3", Content: "running",
			Meta: map[string]string{"kind": "status", "state": "running"}})
	out, folded := bus.TriageClaim(msgs, nil)
	visible := make(map[string]bool)
	for _, m := range out {
		visible[m.ID] = true
	}
	for _, id := range []string{"fyi-0", "status-deadline"} {
		if folded[id] != "" || !visible[id] {
			t.Errorf("%s missing from the digest, folded into %q", id, folded[id])
		}
	}
	if folded["fyi-1"] != "lead" || !visible["status-plain"] || len(out) != len(msgs)-1 {
		t.Errorf("expected exactly one plain FYI to be capped, got %v", folded)
	}
}

// A message that asks questions keeps its own row whatever kind its sender gave it:
// it is never folded into another status nor capped behind a ready lead, and it
// takes no place among the ten capped rows (#86).
func TestTriageNeverFoldsOrCapsAQuestion(t *testing.T) {
	question := bus.ClarifyMarker + " 1. which branch?"
	msgs := []bus.Message{{ID: "lead", ThreadID: "t", From: "peer", Priority: "p1", Content: "ready"}}
	for i := range 11 {
		msgs = append(msgs, bus.Message{ID: fmt.Sprintf("fyi-%d", i), ThreadID: "t", From: "peer", Priority: "p3",
			Content: "FYI", Meta: map[string]string{"kind": "fyi"}})
	}
	msgs = append(msgs, bus.Message{ID: "q-fyi", ThreadID: "t", From: "peer", Priority: "p3", Content: question,
		Meta: map[string]string{"kind": "fyi"}})
	msgs = append(msgs,
		bus.Message{ID: "s1", ThreadID: "u", From: "peer", Priority: "p3", Content: "running",
			Meta: map[string]string{"kind": "status", "state": "running"}},
		bus.Message{ID: "s2", ThreadID: "u", From: "peer", Priority: "p3", Content: "running",
			Meta: map[string]string{"kind": "status", "state": "running"}},
		bus.Message{ID: "q-status", ThreadID: "u", From: "peer", Priority: "p3", Content: question,
			Meta: map[string]string{"kind": "status", "state": "running"}})
	out, folded := bus.TriageClaim(msgs, nil)
	visible := map[string]bool{}
	for _, m := range out {
		visible[m.ID] = true
	}
	for _, id := range []string{"q-fyi", "q-status"} {
		if folded[id] != "" || !visible[id] {
			t.Errorf("%s folded into %q, visible %v", id, folded[id], visible[id])
		}
	}
	// Exactly the oldest plain FYI is capped: the question took none of the ten places.
	plain := 0
	for i := range 11 {
		if visible[fmt.Sprintf("fyi-%d", i)] {
			plain++
		}
	}
	if folded["fyi-0"] != "lead" || plain != 10 {
		t.Errorf("cap: fyi-0 folded into %q, %d plain FYIs visible", folded["fyi-0"], plain)
	}
	// The earlier running status folds into the latest plain one, not into the question.
	if folded["s1"] != "s2" || !visible["s2"] {
		t.Errorf("fold: s1 folded into %q, s2 visible %v", folded["s1"], visible["s2"])
	}
}

// The same guarantee when the question is older than its peers: it is still neither folded nor capped (#86).
func TestTriageNeverFoldsOrCapsAnOlderQuestion(t *testing.T) {
	question := bus.ClarifyMarker + " 1. which branch?"
	msgs := []bus.Message{{ID: "lead", ThreadID: "t", From: "peer", Priority: "p1", Content: "ready"}}
	msgs = append(msgs, bus.Message{ID: "q-fyi", ThreadID: "t", From: "peer", Priority: "p3", Content: question,
		Meta: map[string]string{"kind": "fyi"}})
	for i := range 11 {
		msgs = append(msgs, bus.Message{ID: fmt.Sprintf("fyi-%d", i), ThreadID: "t", From: "peer", Priority: "p3",
			Content: "FYI", Meta: map[string]string{"kind": "fyi"}})
	}
	msgs = append(msgs,
		bus.Message{ID: "s1", ThreadID: "u", From: "peer", Priority: "p3", Content: "running",
			Meta: map[string]string{"kind": "status", "state": "running"}},
		bus.Message{ID: "q-status", ThreadID: "u", From: "peer", Priority: "p3", Content: question,
			Meta: map[string]string{"kind": "status", "state": "running"}},
		bus.Message{ID: "s2", ThreadID: "u", From: "peer", Priority: "p3", Content: "running",
			Meta: map[string]string{"kind": "status", "state": "running"}})
	out, folded := bus.TriageClaim(msgs, nil)
	for _, id := range []string{"q-fyi", "q-status"} {
		if folded[id] != "" {
			t.Errorf("%s folded into %s", id, folded[id])
		}
		found := false
		for _, m := range out {
			found = found || m.ID == id
		}
		if !found {
			t.Errorf("%s missing from the delivered rows", id)
		}
	}
	// The control: the oldest plain FYI is capped and the earlier running status folds.
	if folded["fyi-0"] == "" || folded["s1"] == "" {
		t.Errorf("controls not grouped: %v", folded)
	}
}
