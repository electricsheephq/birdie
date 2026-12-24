package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"birdie/internal/bus"
	"birdie/internal/client"
)

// The tool list is in every conversation's prompt, so the board's part of it
// stays small.
func TestTheBoardToolsStaySmall(t *testing.T) {
	size := 0
	var add func(v any)
	add = func(v any) {
		if s, ok := v.(schema); ok {
			for key, value := range s {
				if text, ok := value.(string); ok && key == "description" {
					size += utf8.RuneCountInString(text)
				}
				add(value)
			}
		}
	}
	for _, tool := range []schema{boardTool, boardPostTool} {
		before := size
		add(tool)
		raw, _ := json.Marshal(tool)
		t.Logf("%s: %d characters of description, %d bytes as JSON", tool["name"], size-before, len(raw))
	}
	if size > 1600 {
		t.Errorf("%d characters, want at most 1600", size)
	}
}

func TestNothingIsPostedUnderAnUnknownConversation(t *testing.T) {
	wrote := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrote = wrote || strings.HasPrefix(r.URL.Path, "/v1/board")
		io.WriteString(w, "{}")
	}))
	defer api.Close()
	t.Setenv("CODEX_THREAD_ID", "")
	unsure := unsureHost{&refusingHost{pushed: make(chan string, 1)}, make(chan struct{}, 1)}
	unsure.id.Store("old")
	for name, c := range map[string]struct {
		host Host
		want string
	}{
		"a registry that can't be read":  {unsure, "Birdie can't tell which conversation this is right now"},
		"Codex before it names a thread": {&codexHost{fallback: procSession()}, "Waiting for Codex to identify this conversation."},
	} {
		srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
		srv.host = c.host
		res, rerr := srv.callTool(context.Background(), json.RawMessage(`{"name":"board_post","arguments":{"job":1,"text":"hello"}}`), new([]bus.Message), new(uint64))
		if rerr != nil {
			t.Fatal(rerr)
		}
		out := res.(map[string]any)
		if text := out["content"].([]map[string]string)[0]["text"]; out["isError"] != true || !strings.Contains(text, c.want) || wrote {
			t.Errorf("%s: %q, wrote = %v", name, text, wrote)
		}
	}
	// Codex names it with the call itself. Grok's can't change while it runs.
	t.Setenv("GROK_SESSION_ID", "")
	for name, host := range map[string]Host{"Codex": &codexHost{noPush: true, fallback: procSession()}, "Grok": &grokHost{fallback: procSession()}} {
		wrote = false
		srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
		srv.host = host
		if _, rerr := srv.callTool(context.Background(), json.RawMessage(`{"name":"board_post","arguments":{"job":1,"text":"hello"},"_meta":{"threadId":"t1"}}`), new([]bus.Message), new(uint64)); rerr != nil || !wrote {
			t.Errorf("%s: nothing was written: %v", name, rerr)
		}
	}
}
