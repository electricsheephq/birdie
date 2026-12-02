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

func callHold(t *testing.T, srv *Server, args string, want string, isError bool) {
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
	callHold(t, srv, `{"clear":true}`, "Hold cleared; held mail comes now.", false)
	srv.host = nil
	callHold(t, srv, `{"minutes":10}`, "Birdie has no session", true)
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
	first := true
	srv, b, h := holdBridge(t, func(api http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/inbox" && r.URL.Query().Get("push") == "1" && first {
				first = false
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
	close(release)
	select {
	case <-nacked:
	case id := <-h.pushed:
		t.Fatalf("pushed leased row during a hold: %s", id)
	case <-time.After(3 * time.Second):
		t.Fatal("pump did not give back the leased row")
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
	case <-time.After(3 * time.Second):
		t.Fatal("pump did not push the release")
	}
}
