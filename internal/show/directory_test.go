package show

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

var noon = time.Date(2030, 5, 6, 12, 0, 0, 0, time.Local)

// running is a session that could take a letter at once.
func running(id, name string, change ...func(*bus.Session)) bus.Session {
	s := bus.Session{ID: id, Name: name, Address: "whole/" + name + "#" + id + "-and-more", ShortAddress: "claude/" + name + "#" + id, Running: true, Warm: true,
		Tier: bus.TierPush, State: bus.StateIdle, ActiveAt: noon, LastSeen: noon}
	for _, c := range change {
		c(&s)
	}
	return s
}

func agent(name, description string, sessions ...bus.Session) bus.Agent {
	a := bus.Agent{Name: name, Description: description, Label: bus.LabelOf(name, nil), Delivery: bus.DeliveryPull, Sessions: sessions}
	picks := bus.PicksSession(a)
	a.PicksSession = &picks
	return a
}

func TestAnOlderDaemonsSilenceIsNoPromise(t *testing.T) {
	a := agent("searcher", "searches the web")
	a.PicksSession = nil
	got := Directory{Agents: []bus.Agent{a}}.lines(t)
	if len(got) != 1 || !strings.Contains(got[0], "may take no letters now") || strings.Contains(got[0], "gets it when") {
		t.Errorf("got %q", got)
	}
}

// lines are the directory's lines after the first, with single spaces.
func (d Directory) lines(t *testing.T) []string {
	t.Helper()
	d.Now = noon
	lines := strings.Split(d.Text(), "\n")[1:]
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return lines
}

func (d Directory) head() string {
	head, _, _ := strings.Cut(d.Text(), "\n")
	return head
}

func same(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestTheDirectoryNamesRolesThenAgentsThenSessions(t *testing.T) {
	d := Directory{Agents: []bus.Agent{
		agent("claude", "coding", running("c1", "speed", func(s *bus.Session) { s.About = "measures" }), running("c2", "manager"),
			running("c3", "room", func(s *bus.Session) { s.GivenName, s.About = "Places", "moves things" })),
		agent("harbour", "keeps the calendar", running("h1", "home", func(s *bus.Session) { s.Default = true })),
		agent("searcher", "searches the web"),
		{Name: "weather", Description: "knows the weather", Delivery: "webhook"},
		agent("me", "You, from the web app"),
	}, Roles: []bus.Role{
		{Name: "lead", Agent: "harbour", Session: "h1", Here: true},
		{Name: "installs", Agent: "claude", Session: "c2", About: "installs things", Here: true},
		{Name: "plugins", Agent: "claude", Session: "c2", Here: true},
	}}
	same(t, d.lines(t),
		"claude/manager#c2 @installs @plugins · installs things · free",
		"claude/home#h1 @lead · keeps the calendar · free",
		"searcher searches the web · no open session; gets it when it next checks or starts",
		"weather knows the weather · gets letters at once",
		"me the user · no open session; gets it when it next checks or starts",
		"claude/speed#c1 says of itself: `measures` · free",
		"claude/room#c3 Places · says of itself: `moves things` · free",
	)
	if head := d.head(); head != "Write to the address on the left. 5 can be reached now." {
		t.Error(head)
	}
}

func TestTheDirectoryTellsWhoeverAsksItsOwnAddress(t *testing.T) {
	no := false
	needy := agent("codex", "")
	needy.PicksSession = &no
	d := Directory{Self: bus.Writer{Agent: "bob", Session: "b1"}, Agents: []bus.Agent{
		agent("claude", "takes letters only for a session"), needy, agent("bob", "", running("b1", "desk"), running("b2", "desk")),
	}}
	same(t, d.lines(t), "claude/desk#b2 free")
	if head := d.head(); head != "You are claude/desk#b1. Write to the address on the left. 1 can be reached now." {
		t.Error(head)
	}
	d.Self.Session = "unknown"
	if head := d.head(); !strings.HasPrefix(head, "Write") {
		t.Error(head)
	}
	d = Directory{Self: bus.Writer{Agent: "bob"}, Agents: []bus.Agent{agent("bob", "")}}
	if text := d.Text(); text != "You are bob. 0 can be reached now." {
		t.Error(text)
	}
}

func TestAnOlderDaemonsAddressHasTheWholeId(t *testing.T) {
	d := Directory{Agents: []bus.Agent{agent("claude", "", running("c1", "room", func(s *bus.Session) { s.ShortAddress = "" }))}}
	same(t, d.lines(t), "whole/room#c1-and-more free")
}

func TestTheOwnersTextStandsWhereNothingElseSaysWhatItIsFor(t *testing.T) {
	isDefault := func(s *bus.Session) { s.Default = true }
	about := func(s *bus.Session) { s.About = "digs" }
	for _, c := range []struct {
		sessions []bus.Session
		role     string
		want     []string
	}{
		{[]bus.Session{running("c1", "a")}, "", []string{"claude/a#c1 coding · free"}},
		{[]bus.Session{running("c1", "a", isDefault), running("c2", "b")}, "", []string{"claude/a#c1 coding · free", "claude/b#c2 free"}},
		{[]bus.Session{running("c1", "a"), running("c2", "b")}, "", []string{"claude/a#c1 free", "claude/b#c2 free"}},
		{[]bus.Session{running("c1", "a", isDefault, about)}, "", []string{"claude/a#c1 says of itself: `digs` · free"}},
		{[]bus.Session{running("c1", "a", isDefault)}, "leads", []string{"claude/a#c1 @lead · leads · free"}},
	} {
		d := Directory{Agents: []bus.Agent{agent("claude", "coding", c.sessions...)}}
		if c.role != "" {
			d.Roles = []bus.Role{{Name: "lead", Agent: "claude", Session: "c1", About: c.role, Here: true}}
		}
		same(t, d.lines(t), c.want...)
		d.Query = "coding" // is found also where it isn't shown
		same(t, d.lines(t), c.want...)
	}
}

func TestAStateIsSaidInPlainWords(t *testing.T) {
	cold := func(d time.Duration) func(*bus.Session) {
		return func(s *bus.Session) { s.Warm, s.ActiveAt = false, noon.Add(-d) }
	}
	for want, change := range map[string]func(*bus.Session){
		"free":                               func(*bus.Session) {},
		"running":                            func(s *bus.Session) { s.State = "" },
		"working, 2 letters wait":            func(s *bus.Session) { s.State, s.Held = bus.StateBusy, 2 },
		"waits for its user, 1 letter waits": func(s *bus.Session) { s.State, s.Held = bus.StateWaiting, 1 },
		"holds its inbox until 15:00":        func(s *bus.Session) { s.HoldUntil, s.State = noon.Add(3*time.Hour), bus.StateBusy },
		"answers when it looks":              func(s *bus.Session) { s.Tier = bus.TierPull },
		"sees it at its next tool call or end of turn; if idle, it waits for its user": func(s *bus.Session) { s.Tier, s.State, s.Warm = bus.TierTurn, "", false },
		"asleep for 7 h, a letter costs it a cold start":                               cold(7*time.Hour + 10*time.Minute),
		"asleep for 55 min, a letter costs it a cold start":                            cold(55 * time.Minute),
	} {
		d := Directory{Agents: []bus.Agent{agent("claude", "", running("c1", "room", change))}}
		same(t, d.lines(t), "claude/room#c1 "+want)
	}
}

func TestAQueryKeepsOnlyTheLinesThatContainIt(t *testing.T) {
	d := Directory{Agents: []bus.Agent{
		agent("claude", "coding", running("c1", "one", func(s *bus.Session) { s.Cwd = "/home/someone/Garden" }), running("c2", "two", func(s *bus.Session) { s.About = "plants a garden" }),
			running("c3", "garden-3"), running("c4", "four", func(s *bus.Session) { s.GivenName = "Gardener" }), running("c5", "five"), running("c6", "six"), running("c7", "seven"),
			running("c8", "eight", func(s *bus.Session) { s.Cwd = "/garden/other" })),
		agent("searcher", "looks for gardens"), agent("painter", "paints"),
	}, Roles: []bus.Role{{Name: "garden-lead", Agent: "claude", Session: "c5", Here: true}, {Name: "green", Agent: "claude", Session: "c6", About: "waters the garden", Here: true}}}
	d.Query = " GARDEN "
	same(t, d.lines(t), "claude/five#c5 @garden-lead · free", "claude/six#c6 @green · waters the garden · free",
		"searcher looks for gardens · no open session; gets it when it next checks or starts",
		"claude/one#c1 free", "claude/two#c2 says of itself: `plants a garden` · free", "claude/garden-3#c3 free", "claude/four#c4 Gardener · free")
	if head := d.head(); head != "Write to the address on the left. 8 can be reached now; lines that match `garden`: 7." {
		t.Error(head)
	}
	for query, lines := range map[string]int{"claude code": 8, "c7": 1, "whole/seven#c7-and-more": 1, "free": 0, "nowhere": 0} {
		d.Query = query
		if got := d.lines(t); len(got) != lines {
			t.Errorf("%s: %q", query, got)
		}
	}
	d.Query = "nowhere"
	if text := d.Text(); strings.Contains(text, "on the left") {
		t.Error(text)
	}
}

func TestClosedSessionsAreOnlyCountedUnlessAskedFor(t *testing.T) {
	closed := func(id string, hours, held int) bus.Session {
		return running(id, "room", func(s *bus.Session) {
			s.Running, s.Held, s.LastSeen = false, held, noon.Add(-time.Duration(hours)*time.Hour)
		})
	}
	d := Directory{Agents: []bus.Agent{agent("claude", "", closed("c1", 2, 0), closed("c2", 3, 1), running("c3", "room"))}}
	same(t, d.lines(t), "claude/room#c3 free", "Closed, a letter waits for them: 1 (--all shows them)")
	d.Tools = true
	same(t, d.lines(t), "claude/room#c3 free", "Closed, a letter waits for them: 1 (all: true shows them)")
	d.All = true
	same(t, d.lines(t), "claude/room#c3 free", "Closed: a new letter to them is refused until they are open again.",
		"claude/room#c2 closed 3h ago, 1 letter waits", "claude/room#c1 closed 2h ago")
}

func TestARoleWhoseHolderIsntRunningIsNamedAtTheEnd(t *testing.T) {
	d := Directory{Agents: []bus.Agent{agent("claude", "", running("c3", "room"))}, Roles: []bus.Role{
		{Name: "lead", Agent: "claude", Session: "c1"}, {Name: "docs", Agent: "claude", Session: "c2", About: "writes"}, {Name: "here", Agent: "claude", Session: "c3", Here: true}}}
	same(t, d.lines(t), "claude/room#c3 @here · free", "Not open now: @lead, @docs")
	d.Query = "writes"
	same(t, d.lines(t), "Not open now: @docs")
	d.Query = "room"
	same(t, d.lines(t), "claude/room#c3 @here · free")
}

func TestTheDirectoryHasAtMostSixtyLines(t *testing.T) {
	var sessions []bus.Session
	for n := range 70 {
		sessions = append(sessions, running(fmt.Sprintf("c%d", n), fmt.Sprintf("room-%d", n)))
	}
	waiting := running("x", "x", func(s *bus.Session) { s.Running, s.Held = false, 1 })
	for _, all := range []bool{false, true} {
		d := Directory{All: all, Agents: []bus.Agent{agent("claude", "", append(sessions, waiting)...)}, Roles: []bus.Role{{Name: "lead", Agent: "claude", Session: "x"}}}
		lines := strings.Split(d.Text(), "\n")
		left := 14
		if all {
			left = 15 // the closed one too
		}
		if want := fmt.Sprintf("%d more are left out; birdie directory QUERY narrows it.", left); len(lines) != 60 || lines[58] != want {
			t.Errorf("all %v: %d lines, the last %q, want %q", all, len(lines), lines[len(lines)-2:], want)
		}
	}
}

// Codex cuts the middle out of an answer over 10,000 bytes.
func TestALongDirectoryEndsEarlyAndSaysSo(t *testing.T) {
	var sessions []bus.Session
	for n := range 57 {
		sessions = append(sessions, running(fmt.Sprintf("c%d", n), fmt.Sprintf("room-%d", n), func(s *bus.Session) { s.About = strings.Repeat("ä", 120) }))
	}
	text := Directory{Agents: []bus.Agent{agent("claude", "", sessions...)}}.Text()
	lines := strings.Split(text, "\n")
	if want := fmt.Sprintf("%d more are left out; birdie directory QUERY narrows it.", 57-(len(lines)-2)); len(text) > 9500 || lines[len(lines)-1] != want {
		t.Errorf("%d bytes, %d lines, the last %q, want %q", len(text), len(lines), lines[len(lines)-1], want)
	}
}

func TestTheOwnersTextsAreShownOnOneShortLine(t *testing.T) {
	d := Directory{Agents: []bus.Agent{agent("searcher", "one\ntwo\x1b "+strings.Repeat("x", 200))}}
	same(t, d.lines(t), "searcher one two "+strings.Repeat("x", 111)+"… · no open session; gets it when it next checks or starts")
}
