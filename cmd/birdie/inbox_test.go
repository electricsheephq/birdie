package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestInboxPrintsTheDeadlineOnItsOwnLine(t *testing.T) {
	now := time.Date(2030, 7, 10, 12, 0, 0, 0, time.Local)
	deadline := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", Content: "deadline message", CreatedAt: now,
		Meta: map[string]string{"proceed_at": now.Add(time.Hour).Format(time.RFC3339)}}
	ordinary := bus.Message{ID: "msg_2", ThreadID: "thr_2", From: "alice", Content: "ordinary message", CreatedAt: now}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/inbox":
			json.NewEncoder(w).Encode(map[string]any{"messages": []bus.Message{deadline, ordinary}})
		case "/v1/agents":
			json.NewEncoder(w).Encode(map[string]any{"agents": []bus.Agent{{Name: "alice"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	t.Setenv("BIRDIE_TOKEN", "bob-tok")

	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	os.Stdout = f
	if err := inbox(t.Context(), []string{"--as", "bob", "--url", api.URL}); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(out), "\n")
	if len(lines) != 6 || !strings.HasPrefix(lines[0], "── msg_1 ") || lines[1] != deadline.Content ||
		lines[2] != deadline.ProceedLine() || !strings.HasPrefix(lines[3], "── msg_2 ") ||
		lines[4] != ordinary.Content || lines[5] != "" {
		t.Fatalf("inbox printed %q, want both messages and one deadline line", out)
	}
}
