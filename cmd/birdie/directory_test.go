package main

import (
	"encoding/json"
	"strings"
	"testing"

	"birdie/internal/bus"
)

// says calls a tool and returns the text of its answer.
func (b *oldBridge) says(name string, args map[string]any) string {
	b.t.Helper()
	var res struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	raw := b.tool(name, args)
	if err := json.Unmarshal([]byte(raw), &res); err != nil || res.Result.IsError || len(res.Result.Content) != 1 {
		b.t.Fatalf("%s %v: %s", name, args, raw)
	}
	return res.Result.Content[0].Text
}

// address is what stands on the left of the directory's line with text.
func address(t *testing.T, directory, text string) string {
	t.Helper()
	for _, line := range strings.Split(directory, "\n") {
		if strings.Contains(line, text) {
			address, _, _ := strings.Cut(line, " ")
			return address
		}
	}
	t.Fatalf("no line with %q in:\n%s", text, directory)
	return ""
}

// The whole way, through the real programs: a session says what it is for, a
// role gets a text, another session asks the directory and writes to the
// address on the left, and the letter arrives there.
func TestWhoeverIsInTheDirectoryGetsTheLetter(t *testing.T) {
	m := newMachine(t)
	for _, name := range []string{"alice", "bob", "carol"} {
		m.run(nil, "agent", "add", name)
	}
	m.run(nil, "agent", "describe", "carol", "looks things up")
	m.serve("")
	speed, places, bob := m.bridge("", "alice"), m.bridge("", "alice"), m.bridge("", "bob")
	speed.says("introduce", map[string]any{"about": "measures how fast the room is", "name": "room-speed"})
	places.says("introduce", map[string]any{"about": "moves the furniture"}) // shares its folder's name with speed

	nameless := m.client("alice", "")
	m.report(nameless, "a-nameless", "")
	nameless.SetSession("a-nameless")
	wantText(t, m.run(nil, "role", "set", "guide", "alice/a-nameless", "--about", "writes the guide"), "The directory says what it is for: writes the guide")
	m.run(nil, "role", "set", "guide", "alice/a-nameless") // the text stays
	wantText(t, m.run(nil, "role"), "@guide", "writes the guide")
	wantText(t, m.run([]string{"BIRDIE_NAME=bob"}, "board", "roles"), "@guide", "writes the guide")

	directory := bob.says("list_agents", nil)
	wantText(t, directory, "3 can be reached now", "says of itself: `measures how fast the room is`")
	carol := m.client("carol", "")
	for text, read := range map[string]func() string{
		"measures how fast":         func() string { return speed.says("check_inbox", nil) },
		"moves the furniture":       func() string { return places.says("check_inbox", nil) },
		"@guide · writes the guide": func() string { return contents(m.inbox(nameless)) },
		"looks things up":           func() string { return contents(m.inbox(carol)) },
	} {
		to := address(t, directory, text)
		bob.says("send_message", map[string]any{"to": to, "content": "for " + to, "kind": "fyi"})
		if got := read(); !strings.Contains(got, "for "+to) {
			t.Errorf("the letter to %s didn't arrive: %s", to, got)
		}
	}

	// Another session called like the role is no holder, and the owner hears so.
	m.report(nameless, "a-other", "Guide")
	wantText(t, m.run(nil, "role", "set", "guide", "alice/a-nameless"), "Warning: alice/Guide#a-other is called guide too")

	// The command prints the same lines, and lists whoever asked the tool too.
	shown := m.run(nil, "directory")
	for _, line := range strings.Split(directory, "\n")[1:] {
		wantText(t, shown, strings.Join(strings.Fields(line)[1:], " "))
	}
	wantText(t, shown, "5 can be reached now", "bob/")
	if one := m.run(nil, "directory", "FURNITURE"); strings.Count(one, "\n") != 2 {
		t.Errorf("directory FURNITURE:\n%s", one)
	}
	if out, err := m.try(nil, "directory", "two", "words"); err == nil {
		t.Errorf("two queries: %s", out)
	}
	if out, err := m.try(nil, "role", "rm", "guide", "--about", "x"); err == nil {
		t.Errorf("rm with a text: %s", out)
	}
}

func contents(msgs []bus.Message) string {
	var all []string
	for _, m := range msgs {
		all = append(all, m.Content)
	}
	return strings.Join(all, "\n")
}

func TestTheDirectoryAcrossVersions(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("")
	alice, bob := m.bridge(old, "alice"), m.bridge("", "bob")
	bob.says("introduce", map[string]any{"about": "plants flowers", "name": "roses"})
	wantText(t, alice.says("list_agents", nil), `"you": "alice"`, `"name": "bob"`)
	to := address(t, m.run(nil, "directory"), "plants flowers")
	alice.says("send_message", map[string]any{"to": to, "content": "roses, please", "kind": "fyi"})
	wantText(t, bob.says("check_inbox", nil), "roses, please")
	stop()

	m.serve(old)
	bob = m.bridge("", "bob")
	bob.says("check_inbox", nil)
	m.report(m.client("alice", ""), "a1-with-a-long-id", "desk")
	// What the command of this version recommends, the older daemon resolves.
	to = address(t, m.run(nil, "directory", "a1-with"), "alice/")
	if to != "alice/desk#a1-with-a-lon" {
		t.Errorf("address = %s", to)
	}
	text := bob.says("list_agents", nil)
	wantText(t, text, "can be reached now", "answers when it looks")
	if strings.Contains(text, "says of itself") {
		t.Error(text)
	}
	bob.says("send_message", map[string]any{"to": to, "content": "still here", "kind": "fyi"})
	if res := bob.tool("introduce", map[string]any{"about": "plants flowers"}); !strings.Contains(res, "older than this tool") {
		t.Error(res)
	}
}
