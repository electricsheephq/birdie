package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestACPAndWebhookShowKindStateAndVia(t *testing.T) {
	m := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", To: "bob", Content: "update",
		Meta: map[string]string{"kind": "status", "state": "failing", "route": "digest", "kind_source": "sender",
			"kind_warning": "missing", "via": "delegate"}}
	wantVia := "Sent via a delegate of alice, not its main session"
	prompt := acpPrompt(m)
	for _, want := range []string{"Kind: status (failing)\n", wantVia + "\n", "update"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("ACP prompt missing %q: %s", want, prompt)
		}
	}
	for _, hidden := range []string{"route", "kind_source", "kind_warning"} {
		if strings.Contains(prompt, hidden) {
			t.Errorf("ACP prompt exposed %q: %s", hidden, prompt)
		}
	}
	payloads := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads <- payload
	}))
	defer server.Close()
	if err := (&Webhook{}).Deliver(context.Background(), bus.Agent{Config: map[string]string{"url": server.URL}}, m); err != nil {
		t.Fatal(err)
	}
	payload := <-payloads
	if payload["kind"] != "status" || payload["state"] != "failing" || payload["via"] != wantVia || payload["task"] != "update" {
		t.Fatalf("webhook payload = %v", payload)
	}
	for _, hidden := range []string{"route", "kind_source", "kind_warning"} {
		if _, ok := payload[hidden]; ok {
			t.Errorf("webhook exposed %q", hidden)
		}
	}
}
