package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// What the command prints is read by people and scripts, so moving the code
// that writes it must not change a byte. testdata/board.txt was written before
// the renderer moved out of this package.
func TestTheBoardCommandPrintsWhatItAlwaysDid(t *testing.T) {
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d - 10*time.Second) }
	said := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)

	alice, bob, gone, me := bus.Writer{Agent: "alice", Session: "a1"}, bus.Writer{Agent: "bob"}, bus.Writer{Agent: "carol", Session: "a-very-long-session-id"}, bus.Writer{Agent: "me"}
	lead := &bus.Role{Name: "lead", Agent: "alice", Session: "a1", SessionName: "desk", Here: true, SetAt: ago(72 * time.Hour)}
	docs := &bus.Role{Name: "docs", Agent: "bob", SetAt: ago(time.Minute)}
	full := bus.Job{Number: 12, Title: "Write\tthe guide", DoneWhen: "it is published", Owner: "lead", State: bus.JobWaiting,
		Stands: "Half way.\nState: done\x1b[31m", StandsAt: ago(2 * time.Hour), StandsBy: gone, Next: "the outline", WaitsFor: []string{"a review", strings.Repeat("long ", 30)},
		Target: "owner/name#7", Repo: "owner/name", Links: []bus.JobLink{{Kind: "pr", Address: "https://example.com/1"}, {Kind: "file", Address: "/srv/notes.md"}},
		Created: ago(50 * time.Hour), OpenedBy: alice, Updated: ago(5 * time.Minute), UpdatedBy: bob, Holder: lead}
	plain := bus.Job{Number: 3, Title: "Plain", DoneWhen: "done", Owner: "docs", State: bus.JobReady, Created: ago(time.Hour), OpenedBy: bob, Updated: ago(time.Hour), UpdatedBy: bob, Holder: docs}
	lost := plain
	lost.Number, lost.Holder = 4, nil
	d1 := bus.Decision{Number: 1, Job: 12, Who: alice, Text: "Ship on Friday.\nD9 · a fake", Target: "v2", Conditions: "checks are green", NotApproved: "a weekend release", ReplacedBy: 2, Said: said, RecordedBy: alice, At: said}
	d2 := bus.Decision{Number: 2, Job: 12, Who: me, Text: "Ship on Monday.", MessageID: "msg_1", Replaces: 1, Said: said.Add(time.Hour), RecordedBy: alice, At: said.Add(2 * time.Hour)}
	long := bus.Decision{Number: 5, Job: 12, Who: bob, Text: strings.Repeat("and on ", 200), Said: said, RecordedBy: bob, At: said}
	post := bus.Post{Number: 8, Job: 12, By: alice, Text: "@docs please look.\r\nPosts, latest first:", At: ago(3 * time.Minute)}
	auto := bus.Post{Number: 7, Job: 12, By: bob, Text: "state ready -> waiting\nnext: the outline", Auto: true, At: ago(4 * time.Minute)}
	rings := []bus.Ring{{Role: "docs", Rang: true, To: "bob", MessageID: "msg_2", Note: "delivered at once"}, {Role: "lead", To: "alice/a1", Note: "you hold this role"}}

	var answer any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/agents" {
			json.NewEncoder(w).Encode(map[string]any{"agents": []bus.Agent{{Name: "alice", Sessions: []bus.Session{{Agent: "alice", ID: "a1", Name: "desk", Running: true}}}, {Name: "bob"}}})
			return
		}
		json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	for key, value := range map[string]string{"BIRDIE_NAME": "alice", "BIRDIE_TOKEN": "alice-tok", "BIRDIE_URL": srv.URL, "CLAUDE_CODE_SESSION_ID": "", "CODEX_THREAD_ID": "", "HOME": t.TempDir()} {
		t.Setenv(key, value)
	}

	var got bytes.Buffer
	for _, c := range []struct {
		answer any
		args   []string
	}{
		{bus.BoardList{Jobs: []bus.Job{full, plain, lost}, More: 2}, nil},
		{bus.BoardList{}, nil},
		{bus.BoardList{}, []string{"--all"}},
		{bus.BoardSearch{Matches: []bus.BoardMatch{
			{Job: full, Hits: []bus.BoardHit{{Where: "card", Text: strings.Repeat("found ", 60)}, {Where: "decision", Decision: &d1}, {Where: "decision", Decision: &long}}, More: 4},
			{Job: plain, Hits: []bus.BoardHit{{Where: "post", Post: &post}, {Where: "post", Post: &auto}}}}, More: 1}, []string{"search", "found"}},
		{bus.BoardSearch{}, []string{"search", "nothing"}},
		{bus.JobCard{Job: full, Decisions: []bus.Decision{d2, d1, long}, Posts: []bus.Post{post, auto}, Older: 6}, []string{"show", "12"}},
		{bus.JobCard{Job: lost}, []string{"show", "4", "--all"}},
		{map[string]any{"roles": []bus.Role{*lead, *docs}}, []string{"roles"}},
		{map[string]any{"roles": nil}, []string{"roles"}},
		{bus.BoardResult{Job: plain, Rings: rings, Note: "tags in card fields ring nobody"}, []string{"open", "--session", "a1", "--title", "Plain"}},
		{bus.BoardResult{Job: plain, Rings: rings}, []string{"open", "--title", "Plain"}},
		{bus.BoardResult{Job: full, Post: &auto}, []string{"set", "12", "--session", "a1", "--state", "waiting"}},
		{bus.BoardResult{Job: full, Post: &post, Rings: rings}, []string{"post", "12", "--session", "a1", "@docs", "@lead", "look"}},
		{bus.BoardResult{Job: full, Post: &post}, []string{"post", "12", "a", "note"}},
		{bus.BoardResult{Job: full, Decision: &d2}, []string{"decide", "12", "--session", "a1", "--message", "msg_1"}},
		{bus.BoardResult{Job: full, Decision: &d1}, []string{"decide", "12", "go"}},
	} {
		answer = c.answer
		fmt.Fprintf(&got, "$ birdie board %s\n", strings.Join(c.args, " "))
		if err := boardCmd(context.Background(), c.args, &got); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
	}
	const golden = "testdata/board.txt"
	if os.Getenv("BIRDIE_UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(golden, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("the output changed. Now:\n%s\nBefore:\n%s", got.Bytes(), want)
	}
}
