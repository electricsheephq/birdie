package bus_test

import (
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func (d boardDesk) introduce(agent, id, name, about string) bus.Session {
	d.Helper()
	s, err := d.b.Introduce(d.Context(), agent, id, bus.Introduction{About: about, Name: name})
	if err != nil {
		d.Fatal(err)
	}
	return s
}

func (d boardDesk) says(agent, id, name, about string) {
	d.Helper()
	s, err := d.st.GetSession(d.Context(), agent, id)
	if err != nil || s.GivenName != name || s.About != about {
		d.Errorf("%s/%s is called %q and says %q (%v); want %q and %q", agent, id, s.GivenName, s.About, err, name, about)
	}
}

func TestASessionSaysWhatItIsForAndOnlyOfItself(t *testing.T) {
	d := newBoard(t)
	d.report("alice", "alice-2", "desk")
	d.introduce("alice", "alice-1", "room-speed", "  measures\n how fast\tthe room is ")
	d.says("alice", "alice-1", "room-speed", "measures how fast the room is")
	d.says("alice", "alice-2", "", "")
	d.says("bob", "bob-1", "", "")

	d.report("alice", "alice-1", "desk") // a bridge that reports again wipes nothing
	d.says("alice", "alice-1", "room-speed", "measures how fast the room is")
	d.introduce("alice", "alice-1", "", "builds the room")
	d.says("alice", "alice-1", "room-speed", "builds the room")
	d.introduce("alice", "alice-1", "", " ")
	d.says("alice", "alice-1", "", "")

	if _, err := d.b.Introduce(t.Context(), "bob", "alice-1", bus.Introduction{About: "x"}); err == nil {
		t.Error("bob introduced alice's session")
	}
}

func TestAnIntroductionThatBirdieCantTakeIsRefusedAndChangesNothing(t *testing.T) {
	d := newBoard(t)
	d.report("alice", "alice-2", "garden")
	d.introduce("alice", "alice-2", "flowers", "plants flowers")
	d.report("alice", "alice-3", "cellar")
	if err := d.b.EndSession(t.Context(), "alice", "alice-3"); err != nil {
		t.Fatal(err)
	}
	d.introduce("alice", "alice-1", "", "as before")
	for _, c := range []struct{ name, about, want string }{
		{"", strings.Repeat("ä", 121), "over 120 characters"},
		{"room speed", "x", "can't be a name"},
		{strings.Repeat("n", 49), "x", "can't be a name"},
		{"docs", "x", "the name of a role"},
		{"Docs", "x", "the name of a role"},
		{"garden", "x", "another running session of alice"},
		{"flowers", "x", "another running session of alice"},
		{"alice-2", "x", "another running session of alice"},
		{"room", "", "together with the name"},
	} {
		if _, err := d.b.Introduce(t.Context(), "alice", "alice-1", bus.Introduction{About: c.about, Name: c.name}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q, %q: %v; want %q", c.name, c.about, err, c.want)
		}
		d.says("alice", "alice-1", "", "as before")
	}
	d.introduce("alice", "alice-1", "cellar", strings.Repeat("ä", 120)) // a closed session's name is free
	d.introduce("bob", "bob-1", "flowers", "another agent's name is no obstacle")
}

// The name only adds an address. Who takes the letters for the agent alone, and
// at which priority letters arrive, goes by what the bridge reports.
func TestANameASessionGivesItselfIsOnlyAnAddress(t *testing.T) {
	d := newBoard(t)
	d.report("alice", "alice-2", "garden")
	for key, value := range map[string]string{"default_session": "garden", bus.UnrankedKey("garden"): "p3", bus.UnrankedKey("kitchen"): "p1", bus.ReplyLiftKey("kitchen"): "off"} {
		if err := d.st.SetAgentConfig(t.Context(), "alice", key, value); err != nil {
			t.Fatal(err)
		}
	}
	d.introduce("alice", "alice-2", "kitchen", "cooks")
	d.introduce("alice", "alice-1", "office", "writes")
	check := func(to, session, priority string) {
		t.Helper()
		m, err := d.b.Send(t.Context(), "carol", bus.SendInput{To: to, Content: "x"})
		if err != nil || session != "" && m.ToSession != session || m.Priority != priority {
			t.Errorf("%s: session %q, priority %q, %v; want %q, %q", to, m.ToSession, m.Priority, err, session, priority)
		}
	}
	for _, to := range []string{"alice/kitchen", "alice/garden", "alice/kitchen#alice-2", "alice/garden#alice-2", "alice/alice-2", "alice/kitchen#alice"} {
		check(to, "alice-2", "p3")
	}
	check("alice/office", "alice-1", "")
	live, err := d.b.Sessions(t.Context(), d.agent("alice"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range live {
		if s.Default != (s.ID == "alice-2") || s.Name == s.GivenName {
			t.Errorf("session %+v", s)
		}
	}

	// A session can't make itself the default by taking the default's name.
	if err := d.b.EndSession(t.Context(), "alice", "alice-2"); err != nil {
		t.Fatal(err)
	}
	d.report("alice", "alice-3", "attic")
	if err := d.b.ReportSession(t.Context(), "alice", "alice-1", bus.SessionInput{Name: "desk", Tier: bus.TierPull}); err != nil {
		t.Fatal(err)
	}
	d.introduce("alice", "alice-3", "garden", "not the default")
	if err := d.st.SetAgentConfig(t.Context(), "alice", "fallback", "off"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.b.Send(t.Context(), "carol", bus.SendInput{To: "alice", Content: "x"}); !isAddressError(err, bus.SessionRequired) {
		t.Errorf("a letter for alice alone: %v", err)
	}
	// It gives no role either.
	roles, err := d.b.Roles(t.Context(), d.agent("alice"))
	if err != nil || len(roles) != 2 || roles[1].Session != "alice-1" {
		t.Errorf("roles = %+v, %v", roles, err)
	}
}

// The owner's settings find the session by either name, and stay under the
// name it reports.
func TestSettingsForAGivenNameGoToTheReportedOne(t *testing.T) {
	d := newBoard(t)
	d.introduce("alice", "alice-1", "office", "writes")
	for _, address := range []bus.Address{{Agent: "alice", Session: "office"}, {Agent: "alice", Session: "office", ID: "alice-1"}} {
		name, covers, err := d.b.UnrankedTarget(t.Context(), d.agent("alice"), address)
		if err != nil || name != "desk" || len(covers) != 1 {
			t.Errorf("%s: %q, %+v, %v", address, name, covers, err)
		}
	}
}

func TestANewConversationInTheSamePlaceKeepsTheIntroduction(t *testing.T) {
	d := newBoard(t)
	d.introduce("alice", "alice-1", "office", "writes")
	follow := func(id, before string) {
		t.Helper()
		if err := d.b.ReportSession(t.Context(), "alice", id, bus.SessionInput{Name: "desk", Follows: before}); err != nil {
			t.Fatal(err)
		}
	}
	d.report("alice", "alice-known", "desk")
	follow("alice-known", "alice-1") // an earlier conversation, opened again
	d.says("alice", "alice-known", "", "")

	if err := d.b.EndSession(t.Context(), "alice", "alice-1"); err != nil {
		t.Fatal(err)
	}
	follow("alice-new", "alice-1")
	d.says("alice", "alice-new", "office", "writes")
	if m, err := d.b.Send(t.Context(), "carol", bus.SendInput{To: "alice/office", Content: "x"}); err != nil || m.ToSession != "alice-new" {
		t.Errorf("the letter went to %q, %v", m.ToSession, err)
	}
	follow("alice-other", "bob-1") // not one of alice's
	d.says("alice", "alice-other", "", "")
}

// A stand-in id and the real one are one conversation; a subagent and its main
// chat aren't.
func TestAnIntroductionMovesFromAStandInButNotFromASubagent(t *testing.T) {
	d := newBoard(t)
	d.report("alice", "proc-1", "desk")
	d.introduce("alice", "proc-1", "office", "writes")
	if err := d.b.ReportSession(t.Context(), "alice", "real", bus.SessionInput{Name: "desk", Replaces: "proc-1"}); err != nil {
		t.Fatal(err)
	}
	d.says("alice", "real", "office", "writes")
	d.says("alice", "proc-1", "", "")

	d.report("alice", "proc-2", "desk")
	d.introduce("alice", "proc-2", "helper", "helps")
	if err := d.b.ReportSession(t.Context(), "alice", "alice-1", bus.SessionInput{Name: "desk", Replaces: "proc-2", IfRunning: true}); err != nil {
		t.Fatal(err)
	}
	d.says("alice", "alice-1", "", "")
}

func TestAnIntroductionEndsWithTheSessionsEntry(t *testing.T) {
	d := newBoard(t)
	d.introduce("alice", "alice-1", "office", "writes")
	now := time.Now()
	d.b.Now = func() time.Time { return now.Add(bus.SessionKeep + time.Hour) }
	d.report("alice", "alice-2", "desk")
	d.report("alice", "alice-1", "desk") // the same id, a month later
	d.says("alice", "alice-1", "", "")
}

func TestTheTextOfARoleStaysUntilItIsReplaced(t *testing.T) {
	d := newBoard(t)
	set := func(address, want string, about ...string) {
		t.Helper()
		if _, err := d.b.SetRole(t.Context(), "docs", address, about...); err != nil {
			t.Fatal(err)
		}
		roles, err := d.b.Roles(t.Context(), d.agent("alice"))
		if err != nil || roles[0].Name != "docs" || roles[0].About != want {
			t.Errorf("roles = %+v, %v; want %q", roles, err, want)
		}
	}
	set("bob/bob-1", "writes the guide", "writes\nthe guide")
	set("carol/carol-1", "writes the guide")
	if _, err := d.b.SetRole(t.Context(), "docs", "bob/bob-1", strings.Repeat("x", 121)); err == nil {
		t.Error("a text of 121 characters was taken")
	}
	set("carol/carol-1", "", "")
}
