package mcpserver_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// town is a bus as large as a busy one: 9 agents and 40 running sessions, with
// shared folder names, a few introductions, waiting mail and closed sessions.
func town(t *testing.T) boardRoom {
	t.Helper()
	r := newBoardRoom(t, nil)
	add := func(name, delivery, description string) {
		t.Helper()
		if err := r.st.CreateAgent(t.Context(), bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"), Delivery: delivery, CreatedAt: time.Now(),
			Config: map[string]string{"description": description}}); err != nil {
			t.Fatal(err)
		}
	}
	add("claude", bus.DeliveryPull, "Claude Code sessions on this machine: coding, reviews and releases")
	add("codex", bus.DeliveryPull, "Codex sessions on this machine: coding and second reviews")
	add("harbour", bus.DeliveryPull, "Keeps the calendar and the mail of the whole house, and hands work to the others")
	add("weather", "webhook", "Looks up weather, tides and trains; answers in its own time")
	add("archive", "acp", "Finds old notes, minutes and decisions in the archive")
	add("searcher", bus.DeliveryPull, "Searches public posts and news on the web, and sums up what people say about a topic")
	add("painter", bus.DeliveryPull, "Draws pictures and edits short films")
	now := time.Now()
	folders := []string{"kitchen-plans", "garden", "ferry-times", "library", "bridge-repairs", "market-stall", "lighthouse", "school-bus"}
	report := func(agent string, n int) {
		t.Helper()
		folder := folders[n%len(folders)]
		in := bus.SessionInput{Name: folder, Cwd: "/home/someone/projects/" + folder, Branch: fmt.Sprintf("feature/step-%d", n), Tier: bus.TierPush,
			State: []string{bus.StateIdle, bus.StateBusy, bus.StateWaiting}[n%3], ActiveAt: now.Add(-time.Duration(n) * 20 * time.Minute)}
		if agent == "codex" {
			in.Name, in.Cwd, in.Branch, in.State, in.ActiveAt = fmt.Sprintf("codex-0a%06d-787", n), "", "", "", time.Time{}
		}
		if err := r.b.ReportSession(t.Context(), agent, townSession(n), in); err != nil {
			t.Fatal(err)
		}
	}
	for n := range 26 {
		report("claude", n)
	}
	for n := 26; n < 38; n++ {
		report("codex", n)
	}
	report("harbour", 38)
	report("painter", 39)
	return r
}

func townSession(n int) string { return fmt.Sprintf("0a%06d-7870-4f00-8a00-%012d", n, n*7919) }

func (s *session) keep(t *testing.T, name, text string) {
	if dir := os.Getenv("BIRDIE_TEST_KEEP"); dir != "" {
		if err := os.WriteFile(dir+"/"+name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%s: %d characters, %d lines", name, len([]rune(text)), strings.Count(text, "\n")+1)
}

func TestTheAnswerForABusyBusStaysShort(t *testing.T) {
	r := town(t)
	s := r.bridge("alice", inConversation("a1"))
	plain := s.text("list_agents", false, nil)
	s.keep(t, "after-nobody-introduced.txt", plain)
	abouts := []string{"plans the new kitchen and keeps the list of what is missing", "measures how long the ferries take", "writes the guide for visitors",
		"repairs the bridge in the harbour and reports on it every evening"}
	for i, about := range abouts {
		agent := "claude"
		if i == 3 {
			agent = "codex"
		}
		in := bus.Introduction{About: about, Name: fmt.Sprintf("desk-%d", i)}
		if _, err := r.b.Introduce(t.Context(), agent, townSession(i*9), in); err != nil {
			t.Fatal(err)
		}
	}
	for name, address := range map[string]string{"house": "harbour/" + townSession(38), "builder": "claude/" + townSession(1), "second-look": "codex/" + townSession(30)} {
		if _, err := r.b.SetRole(t.Context(), name, address, "answers questions about the "+name+" and decides what comes next"); err != nil {
			t.Fatal(err)
		}
	}
	s.keep(t, "after-full.json", s.text("list_agents", false, map[string]any{"full": true}))
	text := s.text("list_agents", false, nil)
	s.keep(t, "after.txt", text)
	for _, text := range []string{plain, text} {
		if n := len([]rune(text)); n > 6000 {
			t.Errorf("%d characters", n)
		}
		wants(t, text, "42 can be reached now")
	}
}
