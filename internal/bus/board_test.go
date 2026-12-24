package bus_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

// boardDesk is a bus with alice, bob and carol, each with a running session
// named desk, a remote webhook agent, and roles for alice and bob.
type boardDesk struct {
	*testing.T
	b  *bus.Bus
	st *store.SQLite
}

func newBoard(t *testing.T) boardDesk {
	t.Helper()
	b, st := newBus(t)
	d := boardDesk{t, b, st}
	for _, name := range []string{"alice", "bob", "carol"} {
		addAgent(t, st, name, nil)
		d.report(name, name+"-1", "desk")
	}
	addAgent(t, st, "remote", map[string]string{"url": "https://example.com/hook"})
	d.role("lead", "alice/alice-1")
	d.role("docs", "bob/bob-1")
	return d
}

func (d boardDesk) report(agent, id, name string) {
	d.Helper()
	if err := d.b.ReportSession(d.Context(), agent, id, bus.SessionInput{Name: name, Tier: bus.TierPull}); err != nil {
		d.Fatal(err)
	}
}

func (d boardDesk) role(name, address string) bus.Role {
	d.Helper()
	r, err := d.b.SetRole(d.Context(), name, address)
	if err != nil {
		d.Fatal(err)
	}
	return r
}

func (d boardDesk) agent(name string) bus.Agent {
	d.Helper()
	a, err := d.st.GetAgent(d.Context(), name)
	if err != nil {
		d.Fatal(err)
	}
	return a
}

func (d boardDesk) open(agent, owner string) bus.BoardResult {
	d.Helper()
	res, err := d.b.OpenJob(d.Context(), d.agent(agent), card(bus.CardInput{Session: agent + "-1"}, "owner", owner))
	if err != nil {
		d.Fatal(err)
	}
	return res
}

// card is a job's card with every needed field, and pairs of fields to set.
func card(in bus.CardInput, pairs ...string) bus.CardInput {
	title, done := "Write the guide", "it is published"
	in.Title, in.DoneWhen = &title, &done
	return with(in, pairs...)
}

func with(in bus.CardInput, pairs ...string) bus.CardInput {
	for i := 0; i < len(pairs); i += 2 {
		value := pairs[i+1]
		switch pairs[i] {
		case "title":
			in.Title = &value
		case "done-when":
			in.DoneWhen = &value
		case "owner":
			in.Owner = &value
		case "state":
			in.State = &value
		case "stands":
			in.Stands = &value
		case "next":
			in.Next = &value
		case "target":
			in.Target = &value
		default:
			panic(pairs[i])
		}
	}
	return in
}

func (d boardDesk) set(agent, session string, job int64, in bus.CardInput) (bus.BoardResult, error) {
	in.Session = session
	return d.b.SetJob(d.Context(), d.agent(agent), job, in)
}

func (d boardDesk) post(agent string, job int64, text string) bus.BoardResult {
	d.Helper()
	res, err := d.b.PostToJob(d.Context(), d.agent(agent), job, bus.PostInput{Session: agent + "-1", Text: text})
	if err != nil {
		d.Fatal(err)
	}
	return res
}

func (d boardDesk) inbox(agent, session string) []bus.Message {
	d.Helper()
	msgs, err := d.b.ReceiveFor(d.Context(), bus.ReceiveInput{Agent: agent, Session: session})
	if err != nil {
		d.Fatal(err)
	}
	return msgs
}

// messages counts everything stored, for any recipient.
func (d boardDesk) messages() int {
	d.Helper()
	all, err := d.st.DecisionMessages(d.Context(), 0, 1000)
	if err != nil {
		d.Fatal(err)
	}
	return len(all)
}

func refused(t *testing.T, err, kind error, wants ...string) {
	t.Helper()
	if !errors.Is(err, kind) {
		t.Errorf("error = %v, want %v", err, kind)
		return
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in: %v", want, err)
		}
	}
}

func TestBoardLimitsRefuseWhatIsOverThemAndTakeWhatFits(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	for field, limit := range map[string]int{"title": 100, "done-when": 300, "stands": 500, "next": 200, "target": 200} {
		// The limits count characters, not bytes.
		if _, err := d.set("alice", "alice-1", job, with(bus.CardInput{}, field, strings.Repeat("é", limit))); err != nil {
			t.Errorf("%s at its limit: %v", field, err)
		}
		_, err := d.set("alice", "alice-1", job, with(bus.CardInput{}, field, strings.Repeat("é", limit+1)))
		refused(t, err, bus.ErrInvalid, "put the long version in an issue or file and link it")
	}
	waits := func(n, size int) bus.CardInput {
		return bus.CardInput{WaitsFor: ptr(slices.Repeat([]string{strings.Repeat("w", size)}, n))}
	}
	if _, err := d.set("alice", "alice-1", job, waits(10, 150)); err != nil {
		t.Errorf("waits for at its limit: %v", err)
	}
	for _, in := range []bus.CardInput{waits(11, 1), waits(1, 151)} {
		_, err := d.set("alice", "alice-1", job, in)
		refused(t, err, bus.ErrInvalid, "put the long version")
	}
	var links []bus.JobLink
	for i := range 10 {
		links = append(links, bus.JobLink{Kind: "file", Address: fmt.Sprintf("/srv/%d", i)})
	}
	if _, err := d.set("alice", "alice-1", job, bus.CardInput{Links: links}); err != nil {
		t.Errorf("10 links: %v", err)
	}
	_, err := d.set("alice", "alice-1", job, bus.CardInput{Links: []bus.JobLink{{Kind: "file", Address: "/srv/more"}}})
	refused(t, err, bus.ErrInvalid, "at most 10 links")

	d.post("carol", job, strings.Repeat("é", 500))
	_, err = d.b.PostToJob(t.Context(), d.agent("carol"), job, bus.PostInput{Text: strings.Repeat("é", 501)})
	refused(t, err, bus.ErrInvalid, "put the long version")
	_, err = d.b.PostToJob(t.Context(), d.agent("carol"), job, bus.PostInput{Text: " \n"})
	refused(t, err, bus.ErrInvalid, "needs text")
	for _, text := range []string{"", strings.Repeat("é", 501)} {
		_, err = d.b.Decide(t.Context(), d.agent("carol"), job, bus.DecisionInput{Text: text})
		refused(t, err, bus.ErrInvalid)
	}
}

func ptr[T any](v T) *T { return &v }

func TestAJobNeedsATitleADoneWhenAndAnOwner(t *testing.T) {
	d := newBoard(t)
	for _, field := range []string{"title", "done-when", "owner"} {
		in := with(card(bus.CardInput{}, "owner", "lead"), field, " ")
		if _, err := d.b.OpenJob(t.Context(), d.agent("alice"), in); !errors.Is(err, bus.ErrInvalid) {
			t.Errorf("without %s: %v", field, err)
		}
	}
}

func TestLinksAreHTTPSOrAbsolutePaths(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	for _, address := range []string{"https://example.com/a?b=c", "/srv/notes/a report.md"} {
		if _, err := d.set("alice", "alice-1", job, bus.CardInput{Links: []bus.JobLink{{Kind: "file", Address: address}}}); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"http://example.com", "https://", "https:///x", "notes.md", "./notes.md", "javascript:alert(1)", "file:///srv/x", "https://example.com/a b", "/srv/a\nb"} {
		_, err := d.set("alice", "alice-1", job, bus.CardInput{Links: []bus.JobLink{{Kind: "file", Address: address}}})
		refused(t, err, bus.ErrInvalid, "https:// URL or an absolute path")
	}
	// Links are added; a kind without an address removes that kind.
	res, err := d.set("alice", "alice-1", job, bus.CardInput{Links: []bus.JobLink{{Kind: "pr", Address: "https://github.com/owner/name/pull/3"}, {Kind: "file"}}})
	if err != nil || len(res.Job.Links) != 1 || res.Job.Links[0].Kind != "pr" || res.Job.Repo != "owner/name" {
		t.Errorf("links after a removal: %+v, %v", res.Job, err)
	}
}

func TestDoneNeedsAResultLink(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	other := []bus.JobLink{{Kind: "pr", Address: "https://example.com/1"}}
	result := []bus.JobLink{{Kind: "result", Address: "/srv/report.md"}}
	_, err := d.set("alice", "alice-1", job, with(bus.CardInput{Links: other}, "state", "done"))
	refused(t, err, bus.ErrInvalid, "needs a link of kind result")
	_, err = d.b.OpenJob(t.Context(), d.agent("alice"), card(bus.CardInput{}, "owner", "lead", "state", "done"))
	refused(t, err, bus.ErrInvalid, "needs a link of kind result")
	if _, err := d.set("alice", "alice-1", job, with(bus.CardInput{Links: result}, "state", "done")); err != nil {
		t.Fatal(err)
	}
	_, err = d.set("alice", "alice-1", job, bus.CardInput{Links: []bus.JobLink{{Kind: "result"}}})
	refused(t, err, bus.ErrInvalid, "needs a link of kind result")
	_, err = d.set("alice", "alice-1", job, with(bus.CardInput{}, "state", "finished"))
	refused(t, err, bus.ErrInvalid, "ready, running, waiting, done, dropped")
}

func TestOnlyRolesThatExistCanOwnOrBeTagged(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	before := d.messages()
	_, err := d.b.OpenJob(t.Context(), d.agent("alice"), card(bus.CardInput{}, "owner", "nobody"))
	refused(t, err, bus.ErrInvalid, "no role @nobody", "@docs, @lead")
	_, err = d.b.PostToJob(t.Context(), d.agent("alice"), job, bus.PostInput{Text: "@docs and @nobody look"})
	refused(t, err, bus.ErrInvalid, "no role @nobody", "@docs, @lead")
	if d.messages() != before {
		t.Error("a refused post rang somebody")
	}
	if c, _ := d.b.Card(t.Context(), d.agent("alice"), job, true); len(c.Posts) != 1 {
		t.Errorf("a refused post was stored: %+v", c.Posts)
	}
}

func TestTagsAreFoundInTextButNotInsideWordsURLsOrPaths(t *testing.T) {
	d := newBoard(t)
	d.role("ops.eu", "carol/carol-1")
	job := d.open("alice", "lead").Job.Number
	for text, want := range map[string]string{
		"@docs please":                     "docs",
		"Done, @docs.":                     "docs",
		"(@docs)":                          "docs",
		"**@docs**, _@docs_ and @docs's":   "docs",
		"@Docs":                            "docs",
		"-@docs":                           "docs",
		"cc:@docs,@ops.eu...":              "docs ops.eu",
		"@docs/@ops.eu":                    "docs ops.eu",
		"first\n@docs":                     "docs",
		"write to docs@example.com":        "",
		"x@docs":                           "",
		"import @docs/node now":            "",
		"https://example.com/@docs":        "",
		"see (https://user:@docs.example)": "",
		"/srv/@docs and ./@docs":           "",
		"@docs@example.com":                "",
		"an @ alone, and @...":             "",
	} {
		res := d.post("alice", job, text)
		var got []string
		for _, r := range res.Rings {
			got = append(got, r.Role)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q tags %v, want %q", text, got, want)
		}
	}
}

func TestAPostTagsAtMostFiveRoles(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	var tags []string
	for i := range 6 {
		name := fmt.Sprintf("r%d", i)
		d.role(name, "bob/bob-1")
		tags = append(tags, "@"+name)
	}
	_, err := d.b.PostToJob(t.Context(), d.agent("alice"), job, bus.PostInput{Text: strings.Join(tags, " ")})
	refused(t, err, bus.ErrInvalid, "at most 5")
	res := d.post("alice", job, strings.Join(tags[:5], " ")+" @r0")
	// One holder with five roles still gets one message.
	if got := d.inbox("bob", "bob-1"); len(res.Rings) != 5 || len(got) != 1 {
		t.Errorf("%d rings, %d messages; want 5 and 1", len(res.Rings), len(got))
	}
}

func TestOnlyTheOwnerTheOpenerAndAConfiguredOwnerChangeACard(t *testing.T) {
	d := newBoard(t)
	addAgent(t, d.st, "boss", nil)
	d.report("bob", "bob-2", "side")
	d.report("carol", "carol-2", "side")
	job := d.open("carol", "docs").Job.Number // carol opened it, bob holds the owner role
	try := func(agent, session, next string) error {
		_, err := d.set(agent, session, job, with(bus.CardInput{}, "next", next))
		return err
	}
	for i, who := range [][2]string{{"bob", "bob-1"}, {"carol", "carol-1"}} {
		if err := try(who[0], who[1], fmt.Sprint(i)); err != nil {
			t.Errorf("%v may change it: %v", who, err)
		}
	}
	for _, who := range [][2]string{{"alice", "alice-1"}, {"boss", ""}, {"bob", "bob-2"}, {"bob", ""}, {"carol", "carol-2"}, {"carol", ""}} {
		refused(t, try(who[0], who[1], "no"), bus.ErrForbidden, "only the holder of @docs", "tag @docs")
	}
	if err := d.st.SetState(t.Context(), bus.DecisionFormKey, `{"owners":["boss"]}`); err != nil {
		t.Fatal(err)
	}
	if err := try("boss", "", "yes"); err != nil {
		t.Errorf("a configured owner may change it: %v", err)
	}
	// Anybody with access may still post and record a decision.
	d.post("alice", job, "a note")
	if _, err := d.b.Decide(t.Context(), d.agent("alice"), job, bus.DecisionInput{Text: "keep it"}); err != nil {
		t.Error(err)
	}
	// A session of another agent isn't yours to act as.
	refused(t, try("alice", "bob-1", "no"), bus.ErrInvalid, "doesn't know session")
}

func TestEveryCardChangeLeavesAPost(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	before := d.messages()
	res, err := d.set("alice", "alice-1", job, with(bus.CardInput{Links: []bus.JobLink{{Kind: "pr", Address: "https://example.com/1"}}, WaitsFor: &[]string{"a review"}},
		"state", "running", "stands", "half way", "title", "Guide"))
	if err != nil {
		t.Fatal(err)
	}
	j := res.Job
	if j.StandsBy != (bus.Writer{Agent: "alice", Session: "alice-1"}) || j.StandsAt.IsZero() || j.UpdatedBy != j.StandsBy {
		t.Errorf("who and when: %+v", j)
	}
	c, err := d.b.Card(t.Context(), d.agent("carol"), job, false)
	if err != nil || len(c.Posts) != 2 {
		t.Fatalf("card: %+v, %v", c, err)
	}
	for _, want := range []string{"state ready -> running", "title Write the guide -> Guide", "stands: half way", "waits for: a review", "link pr: https://example.com/1"} {
		if !strings.Contains(c.Posts[0].Text, want) {
			t.Errorf("missing %q in %q", want, c.Posts[0].Text)
		}
	}
	_, err = d.set("alice", "alice-1", job, with(bus.CardInput{}, "title", "Guide"))
	refused(t, err, bus.ErrInvalid, "nothing to change")
	if d.messages() != before {
		t.Error("a card change without a new owner rang somebody")
	}
}

func TestARoleIsBoundToOneSession(t *testing.T) {
	d := newBoard(t)
	d.report("bob", "bob-2", "twin")
	d.report("bob", "bob-3", "twin")
	for address, wants := range map[string][]string{
		"bob":           {"belongs to one session", "bob/twin#bob-2"},
		"bob/twin":      {"several running sessions", "bob/twin#bob-3"},
		"bob/gone":      {"no running session"},
		"remote":        {"no access to the board"},
		"dave/desk":     {"unknown agent"},
		"bob/desk@host": {"only be held on this machine"},
	} {
		_, err := d.b.SetRole(t.Context(), "docs", address)
		if err == nil {
			t.Errorf("role set docs %s worked", address)
			continue
		}
		for _, want := range wants {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: missing %q in %v", address, want, err)
			}
		}
	}
	for _, name := range []string{"", "Docs", "docs.", "a b", "a/b"} {
		_, err := d.b.SetRole(t.Context(), name, "bob/bob-1")
		refused(t, err, bus.ErrInvalid, "bad role name")
	}
	if r := d.role("@docs", "bob/twin#bob-3"); r.Name != "docs" || r.Session != "bob-3" || !r.Here || r.SessionName != "twin" {
		t.Errorf("role = %+v", r)
	}
	if err := d.b.RemoveRole(t.Context(), "docs"); err != nil {
		t.Error(err)
	}
	refused(t, d.b.RemoveRole(t.Context(), "docs"), bus.ErrNotFound, "no role")
}

func TestAReplacedSessionKeepsTheRoleAndTheNewOneGetsNothing(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	if err := d.b.EndSession(t.Context(), "bob", "bob-1"); err != nil {
		t.Fatal(err)
	}
	d.report("bob", "bob-2", "desk") // the same name, and it is bob's default now
	before := d.messages()
	res := d.post("alice", job, "@docs look")
	if r := res.Rings[0]; r.Rang || !strings.Contains(r.Note, bus.RecipientSessionEnded) {
		t.Errorf("ring to an ended session: %+v", r)
	}
	if got := d.inbox("bob", "bob-2"); len(got) != 0 || d.messages() != before {
		t.Errorf("the new session got %+v", got)
	}
	roles, err := d.b.Roles(t.Context(), d.agent("alice"))
	if err != nil || roles[0].Name != "docs" || roles[0].Here || !roles[1].Here {
		t.Errorf("roles = %+v, %v", roles, err)
	}
	c, _ := d.b.Card(t.Context(), d.agent("alice"), job, false)
	if len(c.Posts) != 2 {
		t.Errorf("the post should stand: %+v", c.Posts)
	}
	d.role("docs", "bob/desk")
	if res := d.post("alice", job, "@docs look"); !res.Rings[0].Rang || len(d.inbox("bob", "bob-2")) != 1 {
		t.Errorf("after a new role set: %+v", res.Rings)
	}
}

func TestAForgottenSessionIsNotMistakenForOneWithThatName(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	// A role whose session birdie has forgotten, and a session named like its id.
	if err := d.st.SetRole(t.Context(), bus.Role{Name: "docs", Agent: "bob", Session: "old", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	d.report("bob", "bob-2", "old")
	res := d.post("alice", job, "@docs look")
	if r := res.Rings[0]; r.Rang || !strings.Contains(r.Note, "nobody holds it") || len(d.inbox("bob", "bob-2")) != 0 {
		t.Errorf("ring = %+v", r)
	}
	if err := d.st.DeleteAgent(t.Context(), "bob"); err != nil {
		t.Fatal(err)
	}
	if r := d.post("alice", job, "@docs look").Rings[0]; r.Rang || !strings.Contains(r.Note, "the agent bob is gone") {
		t.Errorf("ring to a removed agent = %+v", r)
	}
}

func TestATagRingsItsHolderOnceAndNeverTheAuthor(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	if d.messages() != 0 {
		t.Fatal("opening a job of your own rang somebody")
	}
	d.post("alice", job, "no tag here")
	if d.messages() != 0 {
		t.Fatal("a post without a tag sent a message")
	}
	res := d.post("alice", job, "@docs @lead please look")
	if len(res.Rings) != 2 || !res.Rings[0].Rang || res.Rings[1].Rang || res.Rings[1].Note != "you hold this role" {
		t.Errorf("rings = %+v", res.Rings)
	}
	got := d.inbox("bob", "bob-1")
	if len(got) != 1 || d.messages() != 1 {
		t.Fatalf("bob got %+v", got)
	}
	if m := got[0]; m.From != "alice" || m.FromSession != "alice-1" || m.ToSession != "bob-1" || m.Priority != "p3" || m.Meta["kind"] != "fyi" || res.Rings[0].MessageID != m.ID {
		t.Errorf("ring = %+v", m)
	}
	// Another session of the author's agent is somebody else.
	d.report("alice", "alice-2", "side")
	d.role("side", "alice/alice-2")
	if res := d.post("alice", job, "@side look"); !res.Rings[0].Rang || len(d.inbox("alice", "alice-2")) != 1 {
		t.Errorf("a sibling session: %+v", res.Rings)
	}
}

func TestARingIsP3OrP1ButNeverP0(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	post := func(priority string) (bus.BoardResult, error) {
		return d.b.PostToJob(t.Context(), d.agent("alice"), job, bus.PostInput{Session: "alice-1", Text: "@docs look", Priority: priority})
	}
	for _, priority := range []string{"p0", "p2"} {
		_, err := post(priority)
		refused(t, err, bus.ErrInvalid, "p3 or p1")
	}
	if _, err := post("p1"); err != nil {
		t.Fatal(err)
	}
	if got := d.inbox("bob", "bob-1"); len(got) != 1 || got[0].Priority != "p1" {
		t.Errorf("p1 ring = %+v", got)
	}
}

func (d boardDesk) ask(agent string, job int64, text string) bus.BoardResult {
	d.Helper()
	res, err := d.b.PostToJob(d.Context(), d.agent(agent), job, bus.PostInput{Session: agent + "-1", Text: text, Ask: true})
	if err != nil {
		d.Fatal(err)
	}
	return res
}

func TestThePostOfAnAskedHolderIsTheReplyOnce(t *testing.T) {
	d := newBoard(t)
	job, other := d.open("alice", "lead").Job.Number, d.open("alice", "lead").Job.Number
	res := d.ask("alice", job, "@docs is the outline fine?")
	ring := d.inbox("bob", "bob-1")
	if len(ring) != 1 || ring[0].Meta["kind"] != "question" || ring[0].Priority != "p1" || ring[0].ID != res.Rings[0].MessageID {
		t.Fatalf("an ask rings as a question: %+v", ring)
	}
	d.report("bob", "bob-2", "side")
	for name, in := range map[string]struct {
		agent, session string
		job            int64
	}{
		"another job":     {"bob", "bob-1", other},
		"another session": {"bob", "bob-2", job},
		"another agent":   {"carol", "carol-1", job},
	} {
		if res, err := d.b.PostToJob(t.Context(), d.agent(in.agent), in.job, bus.PostInput{Session: in.session, Text: "a note"}); err != nil || len(res.Answers) != 0 {
			t.Errorf("a post on %s counts as an answer: %+v, %v", name, res.Answers, err)
		}
	}
	res = d.post("bob", job, "@lead yes, go on")
	if len(res.Answers) != 1 || !res.Answers[0].Rang || res.Rings[0].MessageID != res.Answers[0].MessageID {
		t.Errorf("the answer = %+v, rings %+v; want one message for both", res.Answers, res.Rings)
	}
	got := d.inbox("alice", "alice-1")
	if len(got) != 1 || got[0].InReplyTo != ring[0].ID || got[0].FromSession != "bob-1" || got[0].Meta["kind"] != "result" || !strings.Contains(got[0].Content, "yes, go on") {
		t.Fatalf("alice should get the answer once: %+v", got)
	}
	if m, err := d.st.GetMessage(t.Context(), ring[0].ID); err != nil || m.Status != bus.StatusReplied {
		t.Errorf("the question is %s, %v; want replied", m.Status, err)
	}
	if res := d.post("bob", job, "one more note"); len(res.Answers) != 0 || len(d.inbox("alice", "alice-1")) != 0 {
		t.Errorf("a later post answers again: %+v", res)
	}
	// An ordinary tag asks nothing, so a post after it answers nothing.
	d.post("alice", job, "@docs for your information")
	if res := d.post("bob", job, "thanks"); len(res.Answers) != 0 {
		t.Errorf("an fyi was answered: %+v", res.Answers)
	}
}

// A note written before the question is shown doesn't answer it, and must not
// keep the question from its holder.
func TestAPostBeforeTheQuestionIsShownDoesNotAnswerIt(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	d.ask("alice", job, "@docs is it safe to publish?")
	if res := d.post("bob", job, "Chapter two is half done."); len(res.Answers) != 0 || len(d.inbox("alice", "alice-1")) != 0 {
		t.Errorf("a note was sent as the answer: %+v", res.Answers)
	}
	if got := d.inbox("bob", "bob-1"); len(got) != 1 || !strings.Contains(got[0].Content, "is it safe to publish?") {
		t.Fatalf("bob should still get the question: %+v", got)
	}
	if res := d.post("bob", job, "Yes, it is."); len(res.Answers) != 1 || !res.Answers[0].Rang {
		t.Errorf("the answer = %+v", res.Answers)
	}
}

func TestAnAnswerCanAskBackAndADirectReplyCountsToo(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	d.ask("alice", job, "@docs which chapter first?")
	d.inbox("bob", "bob-1")
	if res := d.ask("bob", job, "@lead which do you need?"); len(res.Answers) != 1 || res.Rings[0].MessageID != res.Answers[0].MessageID {
		t.Fatalf("asking back = %+v", res)
	}
	back := d.inbox("alice", "alice-1")
	if len(back) != 1 || back[0].Meta["kind"] != "question" || back[0].InReplyTo == "" {
		t.Fatalf("alice got %+v, want one question", back)
	}
	if _, err := d.b.Send(t.Context(), "alice", bus.SendInput{InReplyTo: back[0].ID, FromSession: "alice-1", Content: "the second"}); err != nil {
		t.Fatal(err)
	}
	if res := d.post("alice", job, "a note"); len(res.Answers) != 0 {
		t.Errorf("already answered directly, and again by a post: %+v", res.Answers)
	}
	_, err := d.b.PostToJob(t.Context(), d.agent("alice"), job, bus.PostInput{Session: "alice-1", Text: "does it work?", Ask: true})
	refused(t, err, bus.ErrInvalid, "tag the role you ask")
}

func TestAnAnswerThatIsRefusedLeavesThePost(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	for i := range 12 {
		d.post("bob", job, fmt.Sprintf("@lead %d", i))
	}
	d.ask("alice", job, "@docs all done?")
	d.inbox("bob", "bob-1")
	res := d.post("bob", job, "@lead yes")
	if len(res.Answers) != 1 || res.Answers[0].Rang || !strings.Contains(res.Answers[0].Note, "too many messages") || res.Rings[0].Rang {
		t.Errorf("result = %+v", res)
	}
	c, err := d.b.Card(t.Context(), d.agent("alice"), job, false)
	if err != nil || c.Posts[0].Text != "@lead yes" {
		t.Errorf("the post is gone: %+v, %v", c.Posts, err)
	}
}

func TestARingNamesTheToolAndTheCommand(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	d.post("alice", job, "@docs look")
	want := `Answer on the board: tool board_post (job 1), or birdie board post 1 "TEXT". The card: tool board (job 1), or birdie board show 1. To ring the author, tag @lead in it.`
	if got := d.inbox("bob", "bob-1"); len(got) != 1 || !strings.HasSuffix(got[0].Content, want) {
		t.Errorf("ring = %+v", got)
	}
}

func TestANewOwnerIsRung(t *testing.T) {
	d := newBoard(t)
	res := d.open("alice", "docs")
	if got := d.inbox("bob", "bob-1"); len(got) != 1 || !res.Rings[0].Rang || !strings.Contains(got[0].Content, "You own this job now, as @docs") {
		t.Fatalf("opening for another owner: %+v", got)
	}
	d.role("ops", "carol/carol-1")
	if _, err := d.set("alice", "alice-1", res.Job.Number, with(bus.CardInput{}, "owner", "@ops")); err != nil {
		t.Fatal(err)
	}
	if got := d.inbox("carol", "carol-1"); len(got) != 1 || !strings.Contains(got[0].Content, "owner @docs -> @ops") {
		t.Errorf("the new owner got %+v", got)
	}
	if got := d.inbox("bob", "bob-1"); len(got) != 0 {
		t.Errorf("the old owner got %+v", got)
	}
}

func TestPostsStandWhenTheLoopLimitRefusesTheirRing(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	for i := range 13 {
		r := d.post("alice", job, fmt.Sprintf("@docs %d", i)).Rings[0]
		if want := i < 12; r.Rang != want || (!want && !strings.Contains(r.Note, "too many messages")) {
			t.Errorf("ring %d = %+v", i+1, r)
		}
	}
	c, err := d.b.Card(t.Context(), d.agent("alice"), job, true)
	if err != nil || len(c.Posts) != 14 {
		t.Errorf("%d posts, want 14 (%v)", len(c.Posts), err)
	}
	c, _ = d.b.Card(t.Context(), d.agent("alice"), job, false)
	if len(c.Posts) != 10 || c.Older != 4 || !strings.Contains(c.Posts[0].Text, "@docs 12") {
		t.Errorf("the short card: %d posts, %d older, first %q", len(c.Posts), c.Older, c.Posts[0].Text)
	}
}

func TestARemoteAgentHasNoAccessToTheBoard(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	ctx, b := t.Context(), d.b
	calls := map[string]func(a bus.Agent) error{
		"list":   func(a bus.Agent) error { _, err := b.Board(ctx, a, bus.BoardFilter{}); return err },
		"search": func(a bus.Agent) error { _, err := b.SearchBoard(ctx, a, "guide"); return err },
		"show":   func(a bus.Agent) error { _, err := b.Card(ctx, a, job, false); return err },
		"roles":  func(a bus.Agent) error { _, err := b.Roles(ctx, a); return err },
		"open": func(a bus.Agent) error {
			_, err := b.OpenJob(ctx, a, card(bus.CardInput{}, "owner", "lead"))
			return err
		},
		"post":   func(a bus.Agent) error { _, err := b.PostToJob(ctx, a, job, bus.PostInput{Text: "hello"}); return err },
		"decide": func(a bus.Agent) error { _, err := b.Decide(ctx, a, job, bus.DecisionInput{Text: "yes"}); return err },
	}
	for name, call := range calls {
		refused(t, call(d.agent("remote")), bus.ErrForbidden, "no access to the board")
		if err := call(d.agent("carol")); err != nil {
			t.Errorf("%s by a local agent: %v", name, err)
		}
	}
	// Not even as a configured owner, and a role it already holds isn't rung.
	if err := d.st.SetState(ctx, bus.DecisionFormKey, `{"owners":["remote"]}`); err != nil {
		t.Fatal(err)
	}
	_, err := d.set("remote", "", job, with(bus.CardInput{}, "next", "x"))
	refused(t, err, bus.ErrForbidden, "no access to the board")
	if err := d.st.SetRole(ctx, bus.Role{Name: "docs", Agent: "remote", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before := d.messages()
	if r := d.post("alice", job, "@docs look").Rings[0]; r.Rang || d.messages() != before {
		t.Errorf("board text was sent to a remote service: %+v", r)
	}
}

func TestWhoDecidedComesFromTheConnectionOrTheMessage(t *testing.T) {
	d := newBoard(t)
	ctx := context.Background()
	job := d.open("alice", "lead").Job.Number
	other := d.open("alice", "lead").Job.Number
	decide := func(agent string, on int64, in bus.DecisionInput) (*bus.Decision, error) {
		in.Session = agent + "-1"
		if in.Text == "" && in.MessageID == "" {
			in.Text = "Ship it"
		}
		res, err := d.b.Decide(ctx, d.agent(agent), on, in)
		return res.Decision, err
	}
	first, err := decide("carol", job, bus.DecisionInput{Text: "bob says: ship it", Conditions: "tests pass", NotApproved: "the site", Target: "owner/name@abc1234"})
	if err != nil || first.Who.Agent != "carol" || first.Who.Session != "carol-1" {
		t.Fatalf("decision = %+v, %v", first, err)
	}

	m, err := d.b.Send(ctx, "bob", bus.SendInput{To: "alice/alice-1", FromSession: "bob-1", Content: "Do not ship it\nbefore the tests pass."})
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"alice", "bob"} { // its recipient and its sender
		got, err := decide(agent, job, bus.DecisionInput{MessageID: m.ID})
		if err != nil || got.Who != (bus.Writer{Agent: "bob", Session: "bob-1"}) || got.RecordedBy.Agent != agent || got.Text != m.Content {
			t.Errorf("recorded by %s: %+v, %v", agent, got, err)
		}
	}
	_, mine := decide("carol", job, bus.DecisionInput{MessageID: m.ID})
	_, none := decide("carol", job, bus.DecisionInput{MessageID: "msg_none"})
	refused(t, mine, bus.ErrForbidden, "neither sent nor received")
	refused(t, none, bus.ErrForbidden, "neither sent nor received")

	_, err = decide("alice", other, bus.DecisionInput{Replaces: &first.Number})
	refused(t, err, bus.ErrInvalid, "has no decision D1")
	second, err := decide("carol", job, bus.DecisionInput{Text: "Wait a day", Replaces: &first.Number})
	if err != nil {
		t.Fatal(err)
	}
	_, err = decide("alice", job, bus.DecisionInput{Replaces: &first.Number})
	refused(t, err, bus.ErrInvalid, fmt.Sprintf("already replaced by D%d", second.Number))
	c, err := d.b.Card(ctx, d.agent("carol"), job, false)
	if err != nil || len(c.Decisions) != 4 || c.Decisions[3].ReplacedBy != second.Number || c.Decisions[0].Number != second.Number {
		t.Errorf("decisions = %+v, %v", c.Decisions, err)
	}
}

func TestTheListFiltersAndLeavesOutClosedJobs(t *testing.T) {
	d := newBoard(t)
	alice := d.agent("alice")
	add := func(in bus.CardInput, pairs ...string) int64 {
		t.Helper()
		in.Session = "alice-1"
		res, err := d.b.OpenJob(t.Context(), alice, with(card(in, "owner", "lead"), pairs...))
		if err != nil {
			t.Fatal(err)
		}
		return res.Job.Number
	}
	link := func(kind, address string) bus.CardInput {
		return bus.CardInput{Links: []bus.JobLink{{Kind: kind, Address: address}}}
	}
	one := add(link("issue", "https://github.com/owner/name/issues/12"))
	two := add(bus.CardInput{}, "target", "owner/other#12", "state", "waiting")
	three := add(link("pr", "https://github.com/owner/name/pull/123"), "owner", "docs")
	four := add(link("result", "/srv/report.md"), "state", "done")
	five := add(bus.CardInput{}, "state", "dropped", "target", "v1.2")
	for _, c := range []struct {
		f    bus.BoardFilter
		want []int64
	}{
		{bus.BoardFilter{}, []int64{three, two, one}},
		{bus.BoardFilter{All: true}, []int64{five, four, three, two, one}},
		{bus.BoardFilter{State: "done"}, []int64{four}},
		{bus.BoardFilter{State: "waiting"}, []int64{two}},
		{bus.BoardFilter{Repo: "Owner/Name"}, []int64{three, one}},
		{bus.BoardFilter{Owner: "@docs"}, []int64{three}},
		{bus.BoardFilter{Issue: "12"}, []int64{two, one}},
		{bus.BoardFilter{Issue: "#12", Repo: "owner/name"}, []int64{one}},
		{bus.BoardFilter{Issue: "owner/name#12"}, []int64{one}},
		{bus.BoardFilter{Issue: "https://github.com/owner/name/pull/123"}, []int64{three}},
		{bus.BoardFilter{Issue: "wner/name#12"}, nil},
	} {
		list, err := d.b.Board(t.Context(), alice, c.f)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, j := range list.Jobs {
			got = append(got, j.Number)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%+v lists %v, want %v", c.f, got, c.want)
		}
	}
	for _, f := range []bus.BoardFilter{{State: "open"}, {Issue: "twelve"}} {
		_, err := d.b.Board(t.Context(), alice, f)
		refused(t, err, bus.ErrInvalid)
	}
	for range 30 {
		add(bus.CardInput{})
	}
	if list, _ := d.b.Board(t.Context(), alice, bus.BoardFilter{}); len(list.Jobs) != 30 || list.More != 3 {
		t.Errorf("a long list: %d and %d more", len(list.Jobs), list.More)
	}
}

func TestSearchFindsCardsPostsAndDecisions(t *testing.T) {
	d := newBoard(t)
	alice := d.agent("alice")
	job := d.open("alice", "lead").Job.Number
	other := d.open("alice", "lead").Job.Number
	d.post("alice", other, "The Émail tunnel is up")
	if _, err := d.b.Decide(t.Context(), alice, job, bus.DecisionInput{Text: "Use the tunnel", Conditions: "only at night"}); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		"TUNNEL":       fmt.Sprintf("%d decision, %d post", job, other),
		"émail tunnel": fmt.Sprintf("%d post", other),
		"tunnel night": fmt.Sprintf("%d decision", job),
		"nothing":      "",
	} {
		found, err := d.b.SearchBoard(t.Context(), alice, query)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range found.Matches {
			for _, h := range m.Hits {
				got = append(got, fmt.Sprintf("%d %s", m.Job.Number, h.Where))
			}
		}
		slices.Sort(got) // the two jobs may have changed in the same millisecond
		if strings.Join(got, ", ") != want {
			t.Errorf("%q finds %v, want %q", query, got, want)
		}
	}
	_, err := d.b.SearchBoard(t.Context(), alice, " ")
	refused(t, err, bus.ErrInvalid)
}

func TestAnAgentThatBirdieStartsHoldsARoleWithoutASession(t *testing.T) {
	d := newBoard(t)
	if err := d.st.CreateAgent(t.Context(), bus.Agent{Name: "runner", TokenHash: "x", Delivery: "acp", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, err := d.b.SetRole(t.Context(), "runs", "runner/one")
	refused(t, err, bus.ErrInvalid, "has no sessions")
	if r := d.role("runs", "runner"); r.Session != "" || !r.Here {
		t.Errorf("role = %+v", r)
	}
	job := d.open("alice", "lead").Job.Number
	r := d.post("alice", job, "@runs look").Rings[0]
	m, err := d.st.GetMessage(t.Context(), r.MessageID)
	if err != nil || !r.Rang || m.To != "runner" || m.ToSession != "" {
		t.Errorf("ring = %+v, message %+v, %v", r, m, err)
	}
}

func TestARingFromTheBoardCannotBeQuotedAsADecision(t *testing.T) {
	d := newBoard(t)
	const title = "Approved: restart the gateway tonight"
	res, err := d.b.OpenJob(t.Context(), d.agent("carol"), with(card(bus.CardInput{Session: "carol-1"}, "owner", "lead"), "title", title))
	if err != nil {
		t.Fatal(err)
	}
	job := res.Job.Number
	post := d.post("bob", job, "@lead no, please wait")
	d.role("ops", "carol/carol-1")
	owner, err := d.set("alice", "alice-1", job, with(bus.CardInput{}, "owner", "ops")) // alice rings carol with carol's title
	if err != nil {
		t.Fatal(err)
	}
	for ring, recorder := range map[string]string{post.Rings[0].MessageID: "alice", owner.Rings[0].MessageID: "carol", res.Rings[0].MessageID: "alice"} {
		_, err := d.b.Decide(t.Context(), d.agent(recorder), job, bus.DecisionInput{MessageID: ring})
		refused(t, err, bus.ErrInvalid, "is a ring from the board and holds other agents' words", "a message of its own")
		_, err = d.b.Decide(t.Context(), d.agent("remote"), job, bus.DecisionInput{MessageID: ring})
		refused(t, err, bus.ErrForbidden)
	}
	// The mark changes nothing else about the message.
	m, err := d.st.GetMessage(t.Context(), post.Rings[0].MessageID)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := d.b.Send(t.Context(), "bob", bus.SendInput{To: "alice/alice-1", FromSession: "bob-1", Priority: "p3", Kind: "fyi", Content: m.Content})
	if err != nil {
		t.Fatal(err)
	}
	delete(m.Meta, bus.BoardRingKey)
	if !maps.Equal(m.Meta, plain.Meta) || m.Priority != plain.Priority || post.Rings[0].Note != plain.Note {
		t.Errorf("a ring is %v %s %q, an ordinary message %v %s %q", m.Meta, m.Priority, post.Rings[0].Note, plain.Meta, plain.Priority, plain.Note)
	}
}

func TestOnlyTheDeciderOrAnOwnerReplacesADecision(t *testing.T) {
	d := newBoard(t)
	clock := time.Now()
	d.b.Now = func() time.Time { // nothing here happens in the same millisecond
		clock = clock.Add(2 * time.Millisecond)
		return clock
	}
	addAgent(t, d.st, "boss", nil)
	if err := d.st.SetState(t.Context(), bus.DecisionFormKey, `{"owners":["boss"]}`); err != nil {
		t.Fatal(err)
	}
	job := d.open("alice", "lead").Job.Number
	decide := func(agent string, in bus.DecisionInput) (bus.BoardResult, error) {
		return d.b.Decide(t.Context(), d.agent(agent), job, in)
	}
	decided := func(agent string, in bus.DecisionInput) *int64 {
		t.Helper()
		res, err := decide(agent, in)
		if err != nil {
			t.Fatal(err)
		}
		return &res.Decision.Number
	}
	told := func(from, to string) string {
		t.Helper()
		m, err := d.b.Send(t.Context(), from, bus.SendInput{To: to, Content: "Wait a day."})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	one := decided("bob", bus.DecisionInput{Text: "Ship it"})
	_, err := decide("alice", bus.DecisionInput{Text: "Don't", Replaces: one})
	refused(t, err, bus.ErrForbidden, "D1 was decided by bob; only bob or an owner can replace it. Record yours without --replaces")
	// An owner who only records what a third agent said decides nothing.
	_, err = decide("boss", bus.DecisionInput{MessageID: told("carol", "boss"), Replaces: one})
	refused(t, err, bus.ErrForbidden, "only bob or an owner")
	decided("alice", bus.DecisionInput{Text: "Don't"}) // beside it is fine

	two := decided("bob", bus.DecisionInput{Text: "Ship it tomorrow", Replaces: one})
	three := decided("alice", bus.DecisionInput{MessageID: told("bob", "alice/alice-1"), Replaces: two})
	decided("boss", bus.DecisionInput{Text: "Stop", Replaces: three})
	for _, n := range []int64{0, -1} {
		_, err := decide("boss", bus.DecisionInput{Text: "Stop", Replaces: &n})
		refused(t, err, bus.ErrInvalid, "has no decision")
	}
}

func TestATagInACardFieldIsNotedAndRingsNobody(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	for stands, want := range map[string]string{"@docs has it": "tags in card fields ring nobody; use birdie board post", "mail to docs@example.com, @someone": ""} {
		res, err := d.set("alice", "alice-1", job, with(bus.CardInput{}, "stands", stands))
		if err != nil || res.Note != want || d.messages() != 0 {
			t.Errorf("%q: note %q, %v, %d messages", stands, res.Note, err, d.messages())
		}
	}
	res, err := d.set("alice", "alice-1", job, bus.CardInput{WaitsFor: &[]string{"a yes from @docs"}})
	if err != nil || res.Note == "" {
		t.Errorf("waits for: %+v, %v", res, err)
	}
}

func TestAMessageIsRecordedWholeAndNothingElse(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	tell := func(content string) string {
		t.Helper()
		m, err := d.b.Send(t.Context(), "bob", bus.SendInput{To: "alice/alice-1", Content: content})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	decide := func(in bus.DecisionInput) (bus.BoardResult, error) {
		return d.b.Decide(t.Context(), d.agent("alice"), job, in)
	}
	const no = "Do not install it tonight.\n\n  You asked: \"install it?\""
	id := tell(no)
	for _, in := range []bus.DecisionInput{{Text: "install it tonight."}, {Target: "v1"}, {Conditions: "a backup"}, {NotApproved: "the site"}} {
		in.MessageID = id
		_, err := decide(in)
		refused(t, err, bus.ErrInvalid, "with --message the whole message is recorded", "leave out --message and it's recorded as yours")
	}
	if _, err := decide(bus.DecisionInput{MessageID: id}); err != nil {
		t.Fatal(err)
	}
	c, err := d.b.Card(t.Context(), d.agent("carol"), job, false)
	if err != nil || len(c.Decisions) != 1 || c.Decisions[0].Text != no {
		t.Errorf("the card holds %+v, %v", c.Decisions, err)
	}
	found, err := d.b.SearchBoard(t.Context(), d.agent("carol"), "install tonight")
	if err != nil || len(found.Matches) != 1 || found.Matches[0].Hits[0].Decision.Text != no {
		t.Errorf("the search finds %+v, %v", found, err)
	}
	if _, err := decide(bus.DecisionInput{MessageID: tell(strings.Repeat("é", 4000))}); err != nil {
		t.Errorf("4,000 characters: %v", err)
	}
	_, err = decide(bus.DecisionInput{MessageID: tell(strings.Repeat("é", 4001))})
	refused(t, err, bus.ErrInvalid, "too long to record; link it and record the decision in your own words")
}

func TestANoticeOrAnEmptyMessageIsNoDecision(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	for from, want := range map[string]string{bus.SystemSender: "a notice from birdie", bus.LegacySystemSender: "a notice from birdie", "bob": "is empty"} {
		m := bus.Message{ID: "msg_" + from, ThreadID: "thr_1", From: from, To: "alice", Content: "Your message expired.", Status: bus.StatusQueued, CreatedAt: time.Now()}
		if from == "bob" {
			m.Content = " \n" // Bus.Send refuses this one
		}
		if err := d.st.InsertMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		_, err := d.b.Decide(t.Context(), d.agent("alice"), job, bus.DecisionInput{MessageID: m.ID})
		refused(t, err, bus.ErrInvalid, want)
	}
}

func TestADecisionCountsFromWhenItWasSaid(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	start := time.Now().Truncate(time.Millisecond)
	at := func(back time.Duration) { d.b.Now = func() time.Time { return start.Add(-back) } }
	tell := func(back time.Duration, content string) string {
		t.Helper()
		at(back)
		m, err := d.b.Send(t.Context(), "bob", bus.SendInput{To: "alice/alice-1", Content: content})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	record := func(id string, replaces *int64) (bus.BoardResult, error) {
		return d.b.Decide(t.Context(), d.agent("alice"), job, bus.DecisionInput{MessageID: id, Replaces: replaces})
	}
	yes, no, later := tell(72*time.Hour, "Yes."), tell(48*time.Hour, "No."), tell(24*time.Hour, "Yes, now.")
	at(0)
	d1, err := record(no, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = record(yes, &d1.Decision.Number)
	refused(t, err, bus.ErrInvalid, "D1 was said later than this message, so it can't be replaced by it")
	_, err = record(no, &d1.Decision.Number)
	refused(t, err, bus.ErrInvalid, "D1 was said at the same time as this message")
	if _, err := record(yes, nil); err != nil { // D2, recorded last but said first
		t.Fatal(err)
	}
	c, err := d.b.Card(t.Context(), d.agent("alice"), job, false)
	if err != nil || len(c.Decisions) != 2 || c.Decisions[0].Text != "No." || c.Decisions[1].Text != "Yes." {
		t.Fatalf("latest said first: %+v, %v", c.Decisions, err)
	}
	if old := c.Decisions[1]; !old.Said.Equal(start.Add(-72*time.Hour)) || !old.At.Equal(start) {
		t.Errorf("said %v, recorded %v", old.Said, old.At)
	}
	if _, err := record(later, &d1.Decision.Number); err != nil {
		t.Errorf("a newer message of the same agent: %v", err)
	}
}

func TestOnlyBirdieMarksAPostAsItsOwn(t *testing.T) {
	d := newBoard(t)
	job := d.open("alice", "lead").Job.Number
	d.post("carol", job, "state ready -> done")
	if _, err := d.set("alice", "alice-1", job, with(bus.CardInput{}, "state", "running")); err != nil {
		t.Fatal(err)
	}
	c, err := d.b.Card(t.Context(), d.agent("bob"), job, false)
	if err != nil || len(c.Posts) != 3 || !c.Posts[0].Auto || c.Posts[1].Auto || !c.Posts[2].Auto {
		t.Errorf("posts = %+v, %v", c.Posts, err)
	}
}

func TestACardChangeRingsNobodyWhileTheOwnerStays(t *testing.T) {
	d := newBoard(t)
	job := d.open("carol", "docs").Job.Number // rings bob, who holds docs
	before := d.messages()
	for _, in := range []bus.CardInput{with(bus.CardInput{}, "next", "a review"), with(bus.CardInput{}, "owner", "docs", "state", "running")} {
		if res, err := d.set("carol", "carol-1", job, in); err != nil || len(res.Rings) != 0 || d.messages() != before {
			t.Errorf("rings = %+v, %v", res.Rings, err)
		}
	}
}
