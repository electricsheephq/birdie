package mcpserver_test

import (
	"net/http"
	"strings"
	"testing"

	"birdie"
)

func TestTheBoardToolReadsTheGuide(t *testing.T) {
	alice := newBoardRoom(t, nil).bridge("alice", inConversation("a1"))
	var sections []string
	for _, name := range []string{"start", "messages", "board", "decisions", "safety", "connect"} {
		sections = append(sections, alice.text("board", false, map[string]any{"guide": name, "search": "", "all": false}))
	}
	if whole := strings.Join(sections, "\n\n") + "\n"; whole != birdie.Guide {
		t.Errorf("the sections together aren't the guide:\n%s", whole)
	}
	wants(t, alice.text("board", true, map[string]any{"guide": "frob"}), `no section "frob"; it has start, messages`)
	wants(t, alice.text("board", false, map[string]any{"guide": ""}), "No jobs match.")
}

func TestTheBoardToolSaysThatAnOlderDaemonHasNoGuide(t *testing.T) {
	r := newBoardRoom(t, func(h http.Handler) http.Handler {
		older := http.NewServeMux()
		older.Handle("/", h)
		older.HandleFunc("/v1/guide", http.NotFound)
		return older
	})
	got := r.bridge("alice", inConversation("a1")).text("board", true, map[string]any{"guide": "start"})
	if got != "this birdie has no guide yet; read the README of the version that is running" {
		t.Errorf("%q", got)
	}
}
