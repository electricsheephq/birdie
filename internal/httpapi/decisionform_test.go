package httpapi_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/httpapi"
	"birdie/internal/store"
)

func TestDecisionFormRefusalTeachesOverHTTPBeforeStorageOrDelivery(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, name := range []string{"alice", "eva"} {
		if err := st.CreateAgent(ctx, bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, log)
	api := httpapi.New(b, log)
	request := func(kind, meta string, want int, out any) {
		t.Helper()
		body := `{"to":"eva","kind_aware":true,"content":"DECISION: Approve? Reply: yes | no\nRECOMMEND: yes\nDOOR: two-way\nWAIT: holding\nCONFIDENCE: high","kind":"` + kind + `","meta":` + meta + `}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer alice-tok")
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		if err := json.Unmarshal(res.Body.Bytes(), out); res.Code != want || err != nil {
			t.Fatalf("status %d, wanted %d: %s (%v)", res.Code, want, res.Body, err)
		}
	}
	if err := st.SetState(ctx, bus.DecisionFormKey, `{"mode":"enforce"}`); err != nil {
		t.Fatal(err)
	}
	var refused struct{ Error, Code string }
	request("decision", `{"form":"ok"}`, 400, &refused)
	if refused.Code != "decision_form" {
		t.Errorf("refusal code %q, want decision_form", refused.Code)
	}
	const teaching = `Not sent: a decision for eva must start with the decision block (skill decision-memo). Missing: TARGET, UNDO. Eva was not woken.
Not asking eva to decide (an answer, a result, an approval you pass on)? Send it as kind=result or fyi.
DECISION: <choice>. Reply: yes | no`
	if !strings.HasPrefix(refused.Error, teaching) || !strings.Contains(refused.Error, "GAPS: <unknowns>") {
		t.Fatalf("HTTP error: %q", refused.Error)
	}
	if sent, err := st.Sent(ctx, "alice", "", time.Unix(0, 0), false, 10); err != nil || len(sent) != 0 {
		t.Fatalf("refusal was stored: %d rows, %v", len(sent), err)
	}
	if inbox, err := b.Receive(ctx, "eva", "", 0); err != nil || len(inbox) != 0 {
		t.Fatalf("refusal reached inbox: %d messages, %v", len(inbox), err)
	}

	if err := st.SetState(ctx, bus.DecisionFormKey, `{"mode":"warn"}`); err != nil {
		t.Fatal(err)
	}
	forged := `{"form":"ok","form_missing":"FAKE","form_lint":"wrong_kind"}`
	var warned bus.Message
	request("decision", forged, 201, &warned)
	if warned.Meta["form"] != "incomplete" || warned.Meta["form_missing"] != "TARGET,UNDO" || warned.Meta["form_lint"] != "" ||
		!strings.Contains(warned.Note, "Sent, but in enforce mode this would be refused:") {
		t.Fatalf("HTTP warn: %+v", warned)
	}
	var incident bus.Message
	request("incident", forged, 201, &incident)
	for _, id := range []string{incident.ID, warned.ID} {
		stored, err := st.GetMessage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		want := incident.Meta
		if id == warned.ID {
			want = warned.Meta
		}
		for _, key := range []string{"form", "form_lint", "form_missing"} {
			if stored.Meta[key] != want[key] || id == incident.ID && want[key] != "" {
				t.Errorf("forged %s survived on %s: %v", key, id, stored.Meta)
			}
		}
	}
}
