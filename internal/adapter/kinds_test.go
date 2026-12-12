package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/mcpserver"
)

func TestRecipientsSeeTheDeadlineLine(t *testing.T) {
	created := time.Date(2030, 7, 10, 23, 50, 0, 0, time.Local)
	at := time.Date(2030, 7, 11, 0, 25, 0, 0, time.Local)
	proceed := at.UTC().Format(time.RFC3339)
	m := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "sender", To: "recipient", Content: "update",
		Priority: "p3", Digest: true, CreatedAt: created, Meta: map[string]string{"kind": "fyi", "proceed_at": proceed}}
	line := "The sender proceeds at " + at.Local().Format("Jan 2 15:04") +
		" unless you object. To object, reply before then, starting HOLD. To let the sender go ahead sooner, call ack_message without a note."
	t.Run("MessageText", func(t *testing.T) {
		got := mcpserver.MessageText(m)
		if !strings.Contains(got, line) || strings.Contains(got, "For information:") {
			t.Fatalf("message text = %q, want deadline instead of information framing", got)
		}
	})
	t.Run("PushText pointer", func(t *testing.T) {
		pointer := m
		pointer.Meta = map[string]string{"kind": "fyi", "proceed_at": proceed, "context": strings.Repeat("x", 128<<10)}
		got := mcpserver.PushText(pointer)
		if !strings.Contains(got, "Read it with the birdie get_thread tool") || !strings.Contains(got, line) {
			t.Fatalf("push should show the pointer and the deadline (got %d bytes)", len(got))
		}
	})
	t.Run("ACP", func(t *testing.T) {
		sameDay := m
		sameDay.CreatedAt = at.Add(-time.Minute)
		want := strings.Replace(line, at.Local().Format("Jan 2 15:04"), at.Local().Format("15:04"), 1)
		if got := acpPrompt(sameDay); !strings.Contains(got, want) {
			t.Fatalf("ACP prompt = %q, want %q", got, want)
		}
	})
	t.Run("webhook", func(t *testing.T) {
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
		if err := (&Webhook{}).Deliver(t.Context(), bus.Agent{Config: map[string]string{"url": server.URL}}, m); err != nil {
			t.Fatal(err)
		}
		if got := (<-payloads)["proceed_at"]; got != proceed {
			t.Fatalf("webhook proceed_at = %v, want %q", got, proceed)
		}
	})
}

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

func TestWebhookReplyTemplateSetsKind(t *testing.T) {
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
	m := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", To: "grok-bot", Content: "question"}
	if err := (&Webhook{PublicURL: "http://birdie.example"}).Deliver(context.Background(), bus.Agent{Config: map[string]string{"url": server.URL}}, m); err != nil {
		t.Fatal(err)
	}
	envelope, _ := (<-payloads)["birdie"].(map[string]any)
	replyTo, _ := envelope["reply_to"].(map[string]any)
	var body map[string]string
	if err := json.Unmarshal([]byte(replyTo["body"].(string)), &body); err != nil || body["kind"] != "result" || body["in_reply_to"] != "msg_1" {
		t.Fatalf("reply template = %v (err %v)", replyTo["body"], err)
	}
}
