package mcpserver_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestASessionThatIntroducesItselfIsFoundAndReachedByItsName(t *testing.T) {
	r := newBoardRoom(t, nil)
	h := inConversation("a1")
	alice, other, bob := r.bridge("alice", h), r.bridge("alice", inConversation("a2")), r.bridge("bob", inConversation("b1"))
	other.text("check_inbox", false, nil)
	wants(t, alice.text("introduce", false, map[string]any{"about": "measures how fast the room is", "name": "room-speed"}),
		"Others write to alice/room-speed", "says of itself: `measures how fast the room is`")
	line := "alice/room-speed  says of itself: `measures how fast the room is` · answers when it looks"
	text := bob.text("list_agents", false, map[string]any{"query": "how fast"})
	wants(t, text, line, "1 of the 2")
	if strings.Contains(text, "a2") || strings.Contains(text, "bob") {
		t.Errorf("a query for alice's words: %s", text)
	}
	wants(t, bob.text("send_message", false, map[string]any{"to": "alice/room-speed", "content": "how fast is it?", "kind": "fyi"}), "alice · room-speed only sees this")
	wants(t, alice.text("check_inbox", false, nil), "how fast is it?")

	// The same place after /clear.
	h.setID("a3")
	alice.text("list_agents", false, nil)
	wants(t, bob.text("list_agents", false, nil), line)
	bob.text("send_message", false, map[string]any{"to": "alice/room-speed", "content": "and now?", "kind": "fyi"})
	wants(t, alice.text("check_inbox", false, nil), "and now?")

	wants(t, other.text("introduce", true, map[string]any{"about": "me too", "name": "room-speed"}), "another running session of alice is called room-speed")
	wants(t, alice.text("introduce", true, map[string]any{"name": "speed"}), "about is required")
	wants(t, alice.text("introduce", false, map[string]any{"about": ""}), "Taken back")
	if text := bob.text("list_agents", false, nil); strings.Contains(text, "says of itself") || strings.Contains(text, "room-speed") {
		t.Error(text)
	}
}

func TestFullGivesTheListOfBeforeAsJSON(t *testing.T) {
	r := newBoardRoom(t, nil)
	alice := r.bridge("alice", inConversation("a1"))
	r.bridge("bob", inConversation("b1")).text("check_inbox", false, nil)
	var got struct {
		You    string
		Agents []map[string]any
	}
	if err := json.Unmarshal([]byte(alice.text("list_agents", false, map[string]any{"full": true})), &got); err != nil {
		t.Fatal(err)
	}
	if got.You != "alice" || len(got.Agents) != 2 || got.Agents[1]["name"] != "bob" || got.Agents[1]["sessions"].([]any)[0].(map[string]any)["address"] != "bob/api#b1" {
		t.Errorf("full = %+v", got)
	}
}

func TestAllAddsTheSessionsThatClosed(t *testing.T) {
	r := newBoardRoom(t, nil)
	alice := r.bridge("alice", inConversation("a1"))
	if err := r.b.ReportSession(t.Context(), "bob", "b1", bus.SessionInput{Name: "desk"}); err != nil {
		t.Fatal(err)
	}
	if err := r.b.EndSession(t.Context(), "bob", "b1"); err != nil {
		t.Fatal(err)
	}
	if text := alice.text("list_agents", false, nil); strings.Contains(text, "b1") {
		t.Error(text)
	}
	wants(t, alice.text("list_agents", false, map[string]any{"all": true}), "bob/desk#b1", "closed 0s ago")
}

// Without the routes of this version, the directory lacks roles and
// descriptions, and introduce says what is missing.
func TestABridgeWorksWithAnOlderDaemon(t *testing.T) {
	old := http.NewServeMux()
	r := newBoardRoom(t, func(h http.Handler) http.Handler {
		old.Handle("/", h)
		old.HandleFunc("/v1/roles", http.NotFound)
		old.HandleFunc("/v1/sessions/{id}/introduction", http.NotFound)
		return old
	})
	alice := r.bridge("alice", inConversation("a1"))
	r.bridge("bob", inConversation("b1")).text("check_inbox", false, nil)
	r.role("lead", "bob/b1")
	text := alice.text("list_agents", false, nil)
	wants(t, text, "1 can be reached now", "bob  answers when it looks")
	wants(t, alice.text("introduce", true, map[string]any{"about": "x"}), "nothing was stored", "older than this tool")
}
