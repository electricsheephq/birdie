package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"birdie/internal/bus"
)

// newBoard is a signed-out rig with a role @docs, held by bob's session s1.
func newBoard(t *testing.T) (*rig, bus.Agent) {
	t.Helper()
	r, ctx := newRig(t), context.Background()
	if err := r.b.ReportSession(ctx, "bob", "s1", bus.SessionInput{Name: "api", Tier: bus.TierPush, State: bus.StateIdle}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.b.SetRole(ctx, "docs", "bob/api"); err != nil {
		t.Fatal(err)
	}
	bob, err := r.st.GetAgent(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	return r, bob
}

func (r *rig) openJob(a bus.Agent, title, state string, change ...func(*bus.CardInput)) int64 {
	r.t.Helper()
	owner, done := "docs", "it is published"
	in := bus.CardInput{Session: "s1", Title: &title, DoneWhen: &done, Owner: &owner, State: &state}
	for _, c := range change {
		c(&in)
	}
	res, err := r.b.OpenJob(context.Background(), a, in)
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Job.Number
}

func (r *rig) read(path string, v any) {
	r.t.Helper()
	resp := r.do(http.MethodGet, path, "", nil)
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("%s: %s", path, resp.Status)
	}
	decode(r.t, resp, v)
}

func (r *rig) wantStatus(method, path string, want int) {
	r.t.Helper()
	resp := r.do(method, path, "", nil)
	resp.Body.Close()
	if resp.StatusCode != want {
		r.t.Errorf("%s %s: %s, want %d", method, path, resp.Status, want)
	}
}

func titles(jobs []bus.Job) string {
	var out []string
	for _, j := range jobs {
		out = append(out, j.Title)
	}
	return strings.Join(out, ", ")
}

func TestTheBoardIsReadOnlyAndNeedsASignIn(t *testing.T) {
	r, bob := newBoard(t)
	r.openJob(bob, "Write the guide", bus.JobRunning)
	paths := []string{"/ui/api/board", "/ui/api/board/1", "/ui/api/board/search?q=guide"}
	for _, path := range paths {
		r.wantStatus(http.MethodGet, path, http.StatusUnauthorized)
	}
	r.signIn()
	for _, path := range paths {
		r.wantStatus(http.MethodGet, path, http.StatusOK)
		r.wantStatus(http.MethodPost, path, http.StatusMethodNotAllowed)
	}
}

func TestTheBoardListsOpenJobsAndFiltersThem(t *testing.T) {
	r, bob := newBoard(t)
	r.signIn()
	var list bus.BoardList
	r.read("/ui/api/board", &list)
	if list.Jobs == nil || len(list.Jobs) != 0 {
		t.Fatalf("an empty board = %+v", list)
	}
	r.openJob(bob, "Runs", bus.JobRunning)
	r.openJob(bob, "Waits", bus.JobWaiting, func(in *bus.CardInput) { in.WaitsFor = &[]string{"a yes"} })
	r.openJob(bob, "Finished", bus.JobDone, func(in *bus.CardInput) {
		in.Links = []bus.JobLink{{Kind: bus.LinkResult, Address: "https://example.com/guide"}}
	})
	for path, want := range map[string]string{
		"/ui/api/board":               "Waits, Runs",
		"/ui/api/board?state=waiting": "Waits",
		"/ui/api/board?state=done":    "Finished",
		"/ui/api/board?state=ready":   "",
	} {
		list = bus.BoardList{}
		r.read(path, &list)
		if got := titles(list.Jobs); got != want {
			t.Errorf("%s lists %q, want %q", path, got, want)
		}
	}
	r.read("/ui/api/board?state=waiting", &list)
	if j := list.Jobs[0]; j.Holder == nil || !j.Holder.Here || j.Holder.SessionName != "api" || len(j.WaitsFor) != 1 {
		t.Errorf("the row lacks its holder or what it waits for: %+v", j)
	}
	r.wantStatus(http.MethodGet, "/ui/api/board?state=blocked", http.StatusBadRequest)
}

func TestALongListSaysHowManyJobsItLeavesOut(t *testing.T) {
	r, bob := newBoard(t)
	r.signIn()
	for i := range 32 {
		r.openJob(bob, fmt.Sprintf("Job %d", i), bus.JobReady)
	}
	var list bus.BoardList
	r.read("/ui/api/board?state=ready", &list)
	if len(list.Jobs) != 30 || list.More != 2 {
		t.Fatalf("%d jobs and %d more", len(list.Jobs), list.More)
	}
}

func TestACardShowsDecisionsAndTheLatestPosts(t *testing.T) {
	r, bob := newBoard(t)
	r.signIn()
	ctx := context.Background()
	n := r.openJob(bob, "Write the guide", bus.JobRunning)
	if _, err := r.b.Decide(ctx, bob, n, bus.DecisionInput{Session: "s1", Text: "Publish it", NotApproved: "a new domain"}); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		if _, err := r.b.PostToJob(ctx, bob, n, bus.PostInput{Session: "s1", Text: fmt.Sprintf("<b>post</b> %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	path := fmt.Sprintf("/ui/api/board/%d", n)
	var card bus.JobCard
	r.read(path, &card)
	if card.Job.Title != "Write the guide" || len(card.Decisions) != 1 || card.Decisions[0].Who.Agent != "bob" || card.Decisions[0].NotApproved != "a new domain" {
		t.Errorf("card = %+v", card)
	}
	// The job's own first post makes 13. Text arrives as it was written.
	if len(card.Posts) != 10 || card.Older != 3 || card.Posts[0].Text != "<b>post</b> 11" {
		t.Errorf("%d posts, %d older, the first %q", len(card.Posts), card.Older, card.Posts[0].Text)
	}
	card = bus.JobCard{}
	r.read(path+"?all=1", &card)
	if len(card.Posts) != 13 || card.Older != 0 || !card.Posts[12].Auto {
		t.Errorf("all: %d posts, %d older", len(card.Posts), card.Older)
	}
	for path, want := range map[string]string{
		"/ui/api/board/99":   "the board has no job 99",
		"/ui/api/board/nope": `a job is named by its number, not "nope"`,
	} {
		var refused struct{ Error string }
		resp := r.do(http.MethodGet, path, "", nil)
		decode(t, resp, &refused)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(refused.Error, want) {
			t.Errorf("%s: %s %q, want 404 with %q", path, resp.Status, refused.Error, want)
		}
	}
}

func TestSearchFindsCardsPostsAndDecisions(t *testing.T) {
	r, bob := newBoard(t)
	r.signIn()
	ctx := context.Background()
	n := r.openJob(bob, "Write the guide", bus.JobRunning)
	r.openJob(bob, "Fix the menu", bus.JobReady)
	if _, err := r.b.PostToJob(ctx, bob, n, bus.PostInput{Session: "s1", Text: "The outline is ready"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.b.Decide(ctx, bob, n, bus.DecisionInput{Session: "s1", Text: "Drop the last chapter"}); err != nil {
		t.Fatal(err)
	}
	for q, where := range map[string]string{"GUIDE": "card", "outline ready": "post", "last chapter": "decision"} {
		var found bus.BoardSearch
		r.read("/ui/api/board/search?q="+url.QueryEscape(q), &found)
		if len(found.Matches) != 1 || found.Matches[0].Job.Number != n || found.Matches[0].Hits[0].Where != where {
			t.Errorf("%q found %+v", q, found)
		}
	}
	var none bus.BoardSearch
	r.read("/ui/api/board/search?q=nowhere", &none)
	if none.Matches == nil || len(none.Matches) != 0 {
		t.Errorf("no match = %+v", none)
	}
	r.wantStatus(http.MethodGet, "/ui/api/board/search?q=", http.StatusBadRequest)
}
