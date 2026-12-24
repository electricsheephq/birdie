package mcpserver_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/httpapi"
	"birdie/internal/mcpserver"
	"birdie/internal/show"
	"birdie/internal/store"
)

// boardRoom is a daemon with agents alice and bob, and a bridge for each
// conversation a test needs.
type boardRoom struct {
	*testing.T
	b   *bus.Bus
	url string
}

func newBoardRoom(t *testing.T, wrap func(http.Handler) http.Handler) boardRoom {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, quiet)
	for _, name := range []string{"alice", "bob"} {
		if err := st.CreateAgent(t.Context(), bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	var h http.Handler = httpapi.New(b, quiet)
	if wrap != nil {
		h = wrap(h)
	}
	api := httptest.NewServer(h)
	t.Cleanup(api.Close)
	return boardRoom{t, b, api.URL}
}

// bridge is `birdie mcp` for agent, in the conversation of h.
func (r boardRoom) bridge(agent string, h mcpserver.Host) *session {
	r.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := mcpserver.New(client.New(r.url, agent+"-tok"), agent, "test", false, log.New(io.Discard, "", 0))
	srv.DetectHost = func(string) mcpserver.Host { return h }
	ctx, cancel := context.WithCancel(context.Background())
	go srv.Run(ctx, inR, outW)
	r.Cleanup(func() { inW.Close(); cancel() })
	s := &session{t: r.T, in: inW, out: bufio.NewScanner(outR)}
	s.call("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return s
}

func inConversation(id string) *fakeHost {
	h := &fakeHost{tier: bus.TierPull, pushed: make(chan bus.Message, 8)}
	h.setID(id)
	return h
}

// text calls a tool and returns its answer, which must be a refusal if refused.
func (s *session) text(name string, refused bool, args map[string]any) string {
	s.t.Helper()
	res := s.call("tools/call", map[string]any{"name": name, "arguments": args})
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if res["isError"] != refused {
		s.t.Fatalf("%s %v: isError = %v: %s", name, args, res["isError"], text)
	}
	return text
}

func wants(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func (r boardRoom) role(name, address string) {
	r.Helper()
	if _, err := r.b.SetRole(r.Context(), name, address); err != nil {
		r.Fatal(err)
	}
}

func (r boardRoom) agent(name string) bus.Agent {
	r.Helper()
	a, err := r.b.Authenticate(r.Context(), name+"-tok")
	if err != nil {
		r.Fatal(err)
	}
	return a
}

// job opens a job as alice/a1 with the holder of owner.
func (r boardRoom) job(title, owner string, more ...func(*bus.CardInput)) int64 {
	r.Helper()
	done := "it is published"
	in := bus.CardInput{Session: "a1", Title: &title, DoneWhen: &done, Owner: &owner}
	for _, change := range more {
		change(&in)
	}
	res, err := r.b.OpenJob(r.Context(), r.agent("alice"), in)
	if err != nil {
		r.Fatal(err)
	}
	return res.Job.Number
}

func TestTheBoardToolShowsJobsACardAndWhatASearchFinds(t *testing.T) {
	r := newBoardRoom(t, nil)
	alice, bob := r.bridge("alice", inConversation("a1")), r.bridge("bob", inConversation("b1"))
	if got := alice.text("board", false, nil); got != "No jobs match. Done and dropped ones are listed with all: true." {
		t.Errorf("an empty board: %q", got)
	}
	bob.text("board", false, nil)
	r.role("lead", "alice/a1")
	r.role("docs", "bob/b1")
	state, target, stands, next := "waiting", "owner/name#12", "The outline is ready, two chapters are written.", "Write the last chapter."
	job := r.job("Write the guide", "docs", func(in *bus.CardInput) {
		in.State, in.Target, in.Stands, in.Next, in.WaitsFor = &state, &target, &stands, &next, &[]string{"a review of chapter two"}
	})
	r.job("Move the site", "lead")
	if _, err := r.b.SetJob(r.Context(), r.agent("alice"), r.job("An old one", "lead"), bus.CardInput{Session: "a1", State: ptr("done"), Links: []bus.JobLink{{Kind: bus.LinkResult, Address: "https://example.com/old"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.b.Decide(r.Context(), r.agent("alice"), job, bus.DecisionInput{Session: "a1", Text: "Publish without the last chapter.", NotApproved: "a new domain"}); err != nil {
		t.Fatal(err)
	}
	for i := range 11 {
		if _, err := r.b.PostToJob(r.Context(), r.agent("bob"), job, bus.PostInput{Session: "b1", Text: fmt.Sprintf("Chapter %d is checked.", i+1)}); err != nil {
			t.Fatal(err)
		}
	}

	list := alice.text("board", false, nil)
	t.Logf("\n%s", list)
	wants(t, list, show.Data+"\n1 · waiting · owner/name · @docs (bob/api, here) · Write the guide, The outline is ready", "\n2 · ready · @lead (alice/api, here) · Move the site · ")
	if strings.Contains(list, "An old one") {
		t.Errorf("a done job is listed:\n%s", list)
	}
	card := alice.text("board", false, map[string]any{"job": job})
	t.Logf("\n%s", card)
	wants(t, card, show.Data+"\nJob 1: Write the guide\nState: waiting\n", "NOT approved: a new domain", "Chapter 11 is checked.", "+2 older: set all: true")
	if strings.Index(card, "Decisions:") > strings.Index(card, "Posts, latest first:") {
		t.Errorf("the decisions don't come first:\n%s", card)
	}
	for _, text := range []string{list, card} {
		if n := strings.Count(text, "\n") + 1; n > 30 {
			t.Errorf("%d lines:\n%s", n, text)
		}
	}
	wants(t, alice.text("board", false, map[string]any{"job": job, "all": true}), "Chapter 1 is checked.", "opened, state waiting")
	for _, c := range []struct {
		args map[string]any
		jobs string
	}{
		{map[string]any{"owner": "docs"}, "1"},
		{map[string]any{"repo": "owner/name"}, "1"},
		{map[string]any{"issue": "12"}, "1"},
		{map[string]any{"state": "done"}, "3"},
		{map[string]any{"all": true}, "123"},
		{map[string]any{"search": "chapter three"}, ""},
		{map[string]any{"search": "domain new"}, "1"},
	} {
		text := alice.text("board", false, c.args)
		for _, n := range []string{"1", "2", "3"} {
			if strings.Contains(text, "\n"+n+" · ") != strings.Contains(c.jobs, n) {
				t.Errorf("%v should list %q:\n%s", c.args, c.jobs, text)
			}
		}
	}
	wants(t, alice.text("board", true, map[string]any{"job": 9}), "the board has no job 9")
	wants(t, alice.text("board", true, map[string]any{"state": "blocked"}), "state must be one of ready")
}

func ptr[T any](v T) *T { return &v }
