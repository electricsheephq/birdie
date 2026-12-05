package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/httpapi"
	"birdie/internal/store"
)

func holdBridge(t *testing.T, wrap func(http.Handler) http.Handler) (*Server, *bus.Bus, *pullOnlyHost) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, logger)
	for _, name := range []string{"claude", "peer"} {
		if err := st.CreateAgent(t.Context(), bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	api := httpapi.New(b, logger)
	if wrap != nil {
		api = wrap(api)
	}
	httpServer := httptest.NewServer(api)
	t.Cleanup(httpServer.Close)
	h := &pullOnlyHost{pushed: make(chan string, 4)}
	srv := New(client.New(httpServer.URL, "claude-tok"), "claude", "test", false, log.New(io.Discard, "", 0))
	srv.host = h
	srv.syncSession(t.Context(), h)
	return srv, b, h
}

func callHold(t *testing.T, srv *Server, args string, want string, isError bool) string {
	t.Helper()
	var taken []bus.Message
	v, err := srv.callTool(t.Context(), json.RawMessage(`{"name":"hold_inbox","arguments":`+args+`}`), &taken, new(uint64))
	if err != nil {
		t.Fatalf("%s: RPC error %+v", args, err)
	}
	res := v.(map[string]any)
	out := res["content"].([]map[string]string)[0]["text"]
	if !strings.HasPrefix(out, want) || res["isError"] != isError {
		t.Fatalf("%s: %q, isError = %v; want %q, %v", args, out, res["isError"], want, isError)
	}
	return out
}

func TestHoldToolAcceptsExactlyOneArgumentAndNamesItsEnd(t *testing.T) {
	srv, b, _ := holdBridge(t, nil)
	now := time.Now().Truncate(time.Millisecond)
	b.Now = func() time.Time { return now }
	end := now.Add(30 * time.Minute)
	callHold(t, srv, fmt.Sprintf(`{"until":%q}`, end.Format(time.RFC3339Nano)),
		fmt.Sprintf("Inbox held until %s (local). p0, the owner's messages and birdie notices still come through, and so does a reply you wait for with wait_for_reply. Everything else waits for the end, or for hold_inbox clear.", end.Local().Format("15:04")), false)
	clock := end.Local().Format("15:04")
	callHold(t, srv, fmt.Sprintf(`{"until":%q}`, clock), "Inbox held until "+clock+" (local).", false)
	for _, args := range []string{`{}`, `{"minutes":45,"clear":false}`, `{"minutes":45,"until":"15:30"}`, `{"clear":false}`} {
		callHold(t, srv, args, "Give exactly one", true)
	}
	b.Now = nil
	callHold(t, srv, `{"minutes":720}`, "Inbox held until ", false)
	callHold(t, srv, `{"minutes":721}`, "The longest inbox hold is 12 hours", true)
	const clearText = "Hold cleared; held mail comes with your next delivery."
	if got := callHold(t, srv, `{"clear":true}`, clearText, false); got != clearText {
		t.Fatalf("push clear = %q; want %q", got, clearText)
	}
	srv.host = nil
	callHold(t, srv, `{"minutes":10}`, "Birdie has no session", true)
}

func TestHoldClearPointsPullSessionsToCheckInbox(t *testing.T) {
	for _, mode := range []string{"pull", "pull-only", "turn"} {
		t.Run(mode, func(t *testing.T) {
			srv, b, _ := holdBridge(t, nil)
			if mode == "pull-only" {
				if _, err := b.SetPullOnly(t.Context(), "claude/api", true); err != nil {
					t.Fatal(err)
				}
			} else if err := b.ReportSession(t.Context(), "claude", "s1", bus.SessionInput{Name: "api", Tier: mode}); err != nil {
				t.Fatal(err)
			}
			want := "Hold cleared; held mail comes with your next delivery."
			if mode != "turn" {
				want += " This session isn't pushed to: call check_inbox."
			}
			if got := callHold(t, srv, `{"clear":true}`, want, false); got != want {
				t.Fatalf("clear = %q; want %q", got, want)
			}
		})
	}
}

func TestHoldCacheFollowsTheStandInToTheRealID(t *testing.T) {
	srv, b, _ := holdBridge(t, nil)
	standIn := &plainHost{info: SessionInfo{ID: procID()}}
	srv.host = standIn
	srv.syncSession(t.Context(), standIn)
	callHold(t, srv, `{"minutes":45}`, "Inbox held until ", false)
	want := srv.focusHold.Load().HoldUntil

	real := &plainHost{info: SessionInfo{ID: "real-1"}}
	srv.host = real
	srv.syncSession(t.Context(), real)
	s, err := b.Session(t.Context(), "claude", "real-1")
	if err != nil || !s.HoldUntil.Equal(want) {
		t.Errorf("stored hold = %v, %v; want %v", s.HoldUntil, err, want)
	}
	if cached := srv.focusHold.Load(); cached == nil || cached.ID != "real-1" || !cached.HoldUntil.Equal(want) {
		t.Fatalf("cached hold = %+v; want real-1 held until %v", cached, want)
	}
}

func TestHoldSessionLockDoesNotDelayToolsForTheSameConversation(t *testing.T) {
	srv, _, _ := holdBridge(t, nil)
	srv.syncMu.Lock()
	defer srv.syncMu.Unlock()
	complete := make(chan *rpcError, 1)
	go func() {
		_, err := srv.callTool(t.Context(), json.RawMessage(`{"name":"list_agents"}`), new([]bus.Message), new(uint64))
		complete <- err
	}()
	select {
	case err := <-complete:
		if err != nil {
			t.Fatalf("list_agents: %+v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("list_agents waited for the session report lock")
	}
}

type switchingHoldHost struct {
	*pullOnlyHost
	observed bool
}

func (h *switchingHoldHost) Session() SessionInfo {
	if !h.observed {
		h.observed = true
		return SessionInfo{ID: "calling-session"}
	}
	return SessionInfo{ID: "next-session"}
}

func TestHoldToolCannotMoveToTheNextConversation(t *testing.T) {
	srv, b, host := holdBridge(t, nil)
	srv.host = &switchingHoldHost{pullOnlyHost: host}
	callHold(t, srv, `{"minutes":45}`, "Birdie has no session", true)
	s, err := b.Session(t.Context(), "claude", "next-session")
	if err != nil || !s.HoldUntil.IsZero() {
		t.Fatalf("the next session changed: hold=%v, err=%v", s.HoldUntil, err)
	}
}

func TestHoldBridgeReturnsAnInFlightPushAndHonorsAnExternalClear(t *testing.T) {
	claimed, release, nacked := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	polledAgain := make(chan struct{}, 1)
	var sawPoll, failRefresh atomic.Bool
	srv, b, h := holdBridge(t, func(api http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/v1/sessions/s1" && failRefresh.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.URL.Path == "/v1/inbox" && r.URL.Query().Get("push") == "1" {
				if sawPoll.Swap(true) {
					select {
					case polledAgain <- struct{}{}:
					default:
					}
					api.ServeHTTP(w, r)
					return
				}
				rec := httptest.NewRecorder()
				api.ServeHTTP(rec, r)
				close(claimed)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(rec.Code)
				w.Write(rec.Body.Bytes())
				return
			}
			api.ServeHTTP(w, r)
			if strings.HasSuffix(r.URL.Path, "/nack") {
				nacked <- struct{}{}
			}
		})
	})
	m, err := b.Send(t.Context(), "peer", bus.SendInput{To: "claude/api", Content: "update", Priority: "p3"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); srv.pump(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-claimed:
	case <-time.After(3 * time.Second):
		t.Fatal("pump did not claim")
	}
	callHold(t, srv, `{"minutes":45}`, "Inbox held until ", false)
	failRefresh.Store(true)
	close(release)
	select {
	case <-nacked:
	case id := <-h.pushed:
		t.Fatalf("pushed leased row during a hold: %s", id)
	case <-time.After(3 * time.Second):
		t.Fatal("pump did not give back the leased row")
	}
	select {
	case <-polledAgain:
		t.Error("pump polled again immediately after the hold refresh failed")
	case <-time.After(250 * time.Millisecond):
	}
	// The bridge has not reported since this clear. It must not give the release back.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
		srv.c.BaseURL+"/v1/sessions/s1/hold", strings.NewReader(`{"clear":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer claude-tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clearing externally: %d", resp.StatusCode)
	}
	select {
	case id := <-h.pushed:
		if id != m.ID {
			t.Fatalf("pushed %s, want %s", id, m.ID)
		}
	case <-nacked:
		t.Fatal("gave back the one-shot release")
	case <-time.After(loadedMacWait):
		t.Fatal("pump did not push the release")
	}
}

type readyHoldHost struct {
	Host
	beforeCheck func()
}

func (h *readyHoldHost) conversation() (string, error) {
	h.beforeCheck()
	return hostConversation(h.Host)
}

func TestHoldReturnsClaudeReadyFrameMembersBeforeShowingIt(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, bus.Boundary)
	p0 := f.send(t, "carol", "p0", "stop")
	ready := f.send(t, "alice", "p1", "already in the ready frame")
	last := f.send(t, "bob", "p1", "last row in the claim")
	f.now.Add((3 * time.Second).Milliseconds())
	poll.resume <- func() {
		// The pump has already retained the Claude socket host for this poll.
		// Count its conversation checks to set the hold before the last row,
		// after the first two have entered the ready frame.
		srv := f.srv
		claude := srv.currentHost()
		checks := 0
		host := &readyHoldHost{Host: claude, beforeCheck: func() {
			checks++
			if checks != 3 {
				return
			}
			s, err := srv.c.SetHold(t.Context(), "desk", time.Now().Add(45*time.Minute))
			if err != nil {
				t.Errorf("set hold during frame assembly: %v", err)
			} else {
				srv.focusHold.Store(&s)
			}
			srv.hostMu.Lock()
			srv.host = claude
			srv.hostMu.Unlock()
		}}
		srv.hostMu.Lock()
		srv.host = host
		srv.hostMu.Unlock()
	}
	f.frame(t, p0)
	f.statusIs(t, ready, bus.StatusQueued)
	f.statusIs(t, last, bus.StatusQueued)
}
