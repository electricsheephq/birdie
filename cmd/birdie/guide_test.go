package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"birdie"
	"birdie/internal/bus"
)

var guideSections = []string{"start", "messages", "board", "decisions", "safety", "connect"}

func TestTheGuideIsPrintedAsTheDaemonHasIt(t *testing.T) {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.serve("")
	asAlice := []string{"BIRDIE_NAME=alice"}
	whole := ""
	for _, name := range guideSections {
		text := m.run(asAlice, "guide", name)
		wantText(t, text, "# "+name+"\n")
		whole += "\n" + text
	}
	if whole[1:] != birdie.Guide {
		t.Errorf("the sections together aren't the guide:\n%s", whole)
	}
	if m.run(asAlice, "guide") != m.run(asAlice, "guide", "start") {
		t.Error("the guide without a section isn't its start")
	}
	out, err := m.try(asAlice, "guide", "frob")
	if err == nil {
		t.Error("an unknown section counts as found")
	}
	wantText(t, out, `no section "frob"; it has `+strings.Join(guideSections, ", "))
}

func TestABirdieWithoutAGuideIsNamed(t *testing.T) {
	older := httptest.NewServer(http.NotFoundHandler())
	defer older.Close()
	out, err := newMachine(t).try([]string{"BIRDIE_URL=" + older.URL, "BIRDIE_NAME=alice", "BIRDIE_TOKEN=alice-tok"}, "guide")
	if want := "birdie: this birdie has no guide yet; read the README of the version that is running\n"; err == nil || out != want {
		t.Errorf("%v, %q", err, out)
	}
}

func TestAnOlderDaemonHasNoGuide(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.serve(old)
	out, err := m.try([]string{"BIRDIE_NAME=alice"}, "guide")
	if err == nil {
		t.Error("an older daemon has a guide")
	}
	wantText(t, out, "this birdie has no guide yet")
	wantText(t, m.bridge("", "alice").tool("board", map[string]any{"guide": "start"}), "this birdie has no guide yet")
}

// A guide without one of these parts lets an agent take silence for a yes: a
// reader of an early draft did.
func TestTheGuideHasTheWholeRuleOnActingUnlessSomebodyObjects(t *testing.T) {
	for _, part := range []string{
		"say the time in the text", "read the thread once",
		"only if the receipt's deadline says delivered with no reply, or acked",
		"Any other deadline text, or none, means wait, even if the state is acked",
		"at least 10 minutes before the time", "to a client that shows deadlines",
		"Delivered and acked both count only for something you may decide yourself",
		"never for an install, an owner gate, a public or third-party post, anything that names the owner, or anything that needs an owner's yes",
		"start with HOLD",
		"Silence is never an owner's yes", "Only a message from that owner is the answer", "never of your own question",
		"never from a message. If you aren't sure, ask your user",
	} {
		if !strings.Contains(birdie.Guide, part) {
			t.Errorf("the guide lacks %q", part)
		}
	}
}

// guideCheck finds what a text of the guide names and birdie doesn't have.
type guideCheck struct {
	*machine
	tools        map[string]map[string][]any // arguments by tool, each with its enum
	ring, direct string                      // messages to alice: a question from the board, and another
	dispatch     string                      // the part of main that starts each command
}

func newGuideCheck(t *testing.T) guideCheck {
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	m.serve("")
	alice, bob := m.client("alice", "a1"), m.client("bob", "b1")
	m.run(nil, "role", "set", "docs", "alice/a1")
	title, done, owner := "Guide", "published", "docs"
	if _, err := alice.OpenJob(t.Context(), bus.CardInput{Title: &title, DoneWhen: &done, Owner: &owner}); err != nil {
		t.Fatal(err)
	}
	asked, err := bob.PostToJob(t.Context(), 1, bus.PostInput{Text: "@docs ready?", Ask: true})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := bob.Send(t.Context(), bus.SendInput{To: "alice/a1", Content: "Publish it."})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.inbox(alice); len(got) != 2 {
		t.Fatalf("alice got %+v", got)
	}
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	_, dispatch, _ := strings.Cut(string(source), "\tswitch cmd {\n")
	dispatch, _, _ = strings.Cut(dispatch, "\tdefault:\n")
	g := guideCheck{machine: m, tools: map[string]map[string][]any{}, ring: asked.Rings[0].MessageID, direct: direct.ID, dispatch: dispatch}
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema struct {
					Properties map[string]struct {
						Type string
						Enum []any
					}
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(m.bridge("", "alice").call("tools/list", map[string]any{})), &list); err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Result.Tools {
		g.tools[tool.Name] = map[string][]any{}
		for name, p := range tool.InputSchema.Properties {
			if p.Type == "boolean" {
				p.Enum = []any{"true", "false"}
			}
			g.tools[tool.Name][name] = p.Enum
		}
	}
	return g
}

var (
	codeSpan     = regexp.MustCompile("`([^`\n]+)`")
	toolArgument = regexp.MustCompile(`^([a-z_]+)(?:: |=)(\S+)$`)
)

func (g guideCheck) faults(text string) (faults []string) {
	for line := range strings.Lines(text) {
		spans := codeSpan.FindAllStringSubmatch(line, -1)
		// An argument belongs to a tool that its line names, or else to any.
		tools := map[string]map[string][]any{}
		for _, span := range spans {
			if arguments, ok := g.tools[span[1]]; ok {
				tools[span[1]] = arguments
			}
		}
		if len(tools) == 0 {
			tools = g.tools
		}
		for _, span := range spans {
			if err := g.check(span[1], tools); err != nil {
				faults = append(faults, fmt.Sprintf("%s: %v", span[1], err))
			}
		}
	}
	return faults
}

func (g guideCheck) check(code string, tools map[string]map[string][]any) error {
	if command, ok := strings.CutPrefix(code, "birdie "); ok {
		return g.command(command)
	}
	if code == "@role" || code == "birdie_" || slices.Contains(guideSections, code) {
		return nil
	}
	if _, ok := g.tools[code]; ok {
		if !strings.Contains(birdie.HermesPlugin, `("birdie_`+code+`", "`+code+`",`) {
			return errors.New("Hermes has no such tool")
		}
		return nil
	}
	name, value := code, ""
	if arg := toolArgument.FindStringSubmatch(code); arg != nil {
		name, value = arg[1], arg[2]
	}
	for _, arguments := range tools {
		enum, ok := arguments[name]
		if ok && (value == "" || len(enum) == 0 || slices.Contains(enum, any(value))) && (name != "guide" || slices.Contains(guideSections, value)) {
			return nil
		}
	}
	return errors.New("no such tool or argument")
}

// command runs what the guide says, on the test's own machine. The commands
// that would look at or change the real one are only looked up.
func (g guideCheck) command(line string) error {
	message := g.direct
	if strings.Contains(line, "--answers") {
		message = g.ring
	}
	args := strings.Fields(strings.NewReplacer("--as NAME", "--as alice", "--session ID", "--session a1", `"…"`, "x", "…", "example.com", "MESSAGE_ID", message, "WORDS", "guide", "ROLE", "docs", "NAME", "carol").Replace(line))
	for i := range args {
		if args[i] == "N" {
			args[i] = "1"
		}
	}
	switch args[0] {
	case "board", "guide", "agent", "decisions":
		// CODEX_THREAD_ID names the session, as in an agent's own shell.
		if out, err := g.try([]string{"BIRDIE_NAME=alice", "CODEX_THREAD_ID=a1"}, args...); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	if len(args) > 1 {
		return fmt.Errorf("this test can't check more than the name of birdie %s", args[0])
	}
	if !strings.Contains(g.dispatch, "\tcase \""+args[0]+"\":\n") {
		return errors.New("no such command")
	}
	return nil
}

func TestTheGuideNamesOnlyWhatExists(t *testing.T) {
	g := newGuideCheck(t)
	if n := len(codeSpan.FindAllString(birdie.Guide, -1)); n < 30 {
		t.Errorf("found only %d names in the guide", n)
	}
	for _, fault := range g.faults(birdie.Guide) {
		t.Error(fault)
	}
	for _, invented := range []string{
		"birdie frob", "birdie frob NAME", "birdie rm", "birdie setup frob", "birdie board frob", "birdie board frob N", "birdie board --frob", `birdie board post N --frob "…"`,
		"birdie agent frob NAME", "birdie agent add NAME --frob", "birdie guide frob",
		"frob_message", "birdie_frob", "frob: true", "kind=frob", "guide: frob", "--answers",
		"ask: frob", "board` with `ask: true", "send_message` with `answers: MESSAGE_ID",
	} {
		if len(g.faults("Use `"+invented+"` for it.")) != 1 {
			t.Errorf("%s passes for real", invented)
		}
	}
}
