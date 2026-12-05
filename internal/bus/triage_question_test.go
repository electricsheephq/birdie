package bus_test

import (
	"fmt"
	"testing"

	"birdie/internal/bus"
)

// A message that asks questions keeps its own row whatever kind its sender gave it:
// it is never folded into an earlier status nor capped behind a ready lead (#86).
func TestTriageNeverFoldsOrCapsAQuestion(t *testing.T) {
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
