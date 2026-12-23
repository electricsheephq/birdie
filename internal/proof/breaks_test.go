//go:build proof

package main

// Each test here is one shortest sequence that breaks "a message arrives once
// or its sender is told". They say what should happen, so they fail for as
// long as the break is there.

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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/httpapi"
	"birdie/internal/mcpserver"
	"birdie/internal/store"
)

// screen is a conversation that outlives its bridges.
type screen struct {
	mu    sync.Mutex
	shown map[string]int
}

func (h *screen) Session() mcpserver.SessionInfo {
	return mcpserver.SessionInfo{ID: "s1", Name: "api", ActiveAt: time.Now()}
}
func (h *screen) Tier() string            { return bus.TierPush }
func (h *screen) Observe(json.RawMessage) {}
func (h *screen) Push(_ context.Context, _ string, m bus.Message) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shown[m.Content]++
	return nil
}
func (h *screen) total() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, k := range h.shown {
		n += k
	}
	return n
}

type small struct {
	b    *bus.Bus
	st   *store.SQLite
	url  string
	skip atomic.Int64 // how far the bus's clock is ahead
	// lose, if set, says what happens to a request: "" goes through,
	// "request" never reaches the daemon, "answer" is lost after it acted.
	lose atomic.Pointer[func(*http.Request) string]
}

func newSmall(t *testing.T) *small {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	must(err)
	t.Cleanup(func() { st.Close() })
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := &small{st: st, b: bus.New(st, quiet)}
	w.b.Now = func() time.Time { return time.Now().Add(time.Duration(w.skip.Load())) }
	for _, n := range []string{"claude", "peer"} {
		must(st.CreateAgent(context.Background(), bus.Agent{Name: n, TokenHash: bus.HashToken(n), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}))
	}
	must(w.b.ReportSession(context.Background(), "claude", "s1", bus.SessionInput{Name: "api", Tier: bus.TierPush}))
	api := httpapi.New(w.b, quiet)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch f := w.lose.Load(); {
		case f == nil:
			api.ServeHTTP(rw, r)
		default:
			switch (*f)(r) {
			case "request":
				panic(http.ErrAbortHandler)
			case "answer":
				api.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			default:
				api.ServeHTTP(rw, r)
			}
		}
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(srv.Close)
	w.url = srv.URL
	return w
}

// bridge starts a bridge for h and returns how to end it.
func (w *small) bridge(h *screen) (stop func()) {
	s := mcpserver.New(client.New(w.url, "claude"), "claude", "proof", false, log.New(io.Discard, "", 0))
	s.DetectHost = func(string) mcpserver.Host { return h }
	in, feed := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx, in, io.Discard) }()
	fmt.Fprintln(feed, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"claude"}}}`)
	fmt.Fprintln(feed, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return func() { cancel(); feed.Close(); <-done }
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("never happened: " + what)
}

// 1. Three messages are shown. 2. One confirmation doesn't get through, so the
// bridge leaves the other two unconfirmed as well. 3. The bridge dies. 4. The
// leases run out. 5. A new bridge for the same conversation shows all three again.
func TestABridgeThatDiesAfterALostConfirmationRepeatsNothing(t *testing.T) {
	w, h := newSmall(t), &screen{shown: map[string]int{}}
	for i := range 3 {
		_, err := w.b.Send(context.Background(), "peer", bus.SendInput{To: "claude/s1", Content: fmt.Sprint("message ", i), Priority: "p1"})
		must(err)
	}
	var lost atomic.Int64
	f := func(r *http.Request) string {
		if strings.HasSuffix(r.URL.Path, "/ack") && lost.Add(1) == 1 {
			return "request"
		}
		return ""
	}
	w.lose.Store(&f)
	stop := w.bridge(h)
	eventually(t, "three shown and one confirmation lost", func() bool { return h.total() == 3 && lost.Load() >= 1 })
	time.Sleep(200 * time.Millisecond) // any other confirmations get out
	dead := func(*http.Request) string { return "request" }
	w.lose.Store(&dead) // it dies without a goodbye
	stop()
	w.lose.Store(nil)
	w.skip.Store(int64(client.Lease + time.Second))
	defer w.bridge(h)()
	eventually(t, "every message confirmed", func() bool {
		n, err := w.b.Unread(context.Background(), bus.ReceiveInput{Agent: "claude", Session: "s1"})
		return err == nil && n == 0 && confirmed(w)
	})
	for m, n := range h.shown {
		if n != 1 {
			t.Errorf("%q was shown %d times", m, n)
		}
	}
}

func confirmed(w *small) bool {
	msgs, err := w.b.Sent(context.Background(), "peer", "", time.Now().Add(-time.Hour), false, 50)
	must(err)
	for _, m := range msgs {
		if m.Status != bus.StatusDelivered {
			return false
		}
	}
	return len(msgs) > 0
}

// 1. The daemon saves a message. 2. Its answer is lost. 3. The sender sees an
// error and sends again, as anyone would. 4. Both arrive.
func TestASendRetriedAfterALostAnswerArrivesOnce(t *testing.T) {
	w, h := newSmall(t), &screen{shown: map[string]int{}}
	var sends atomic.Int64
	f := func(r *http.Request) string {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" && sends.Add(1) == 1 {
			return "answer"
		}
		return ""
	}
	w.lose.Store(&f)
	peer, in := client.New(w.url, "peer"), bus.SendInput{To: "claude/s1", Content: "once", Priority: "p1"}
	if _, err := peer.Send(context.Background(), in); err == nil {
		t.Fatal("the first send should have failed for the sender")
	}
	_, err := peer.Send(context.Background(), in)
	must(err)
	defer w.bridge(h)()
	eventually(t, "every message confirmed", func() bool { return confirmed(w) })
	if n := h.total(); n != 1 {
		t.Errorf("shown %d times", n)
	}
}

// receiver is a webhook that takes a message just as the daemon stops.
type receiver struct {
	got  atomic.Int64
	then func()
}

func (r *receiver) Kind() string { return "webhook" }
func (r *receiver) Deliver(context.Context, bus.Agent, bus.Message) error {
	r.got.Add(1)
	r.then()
	return nil
}

// 1. The daemon posts a message to a webhook, which accepts it. 2. The daemon
// stops before noting that. 3. It starts again and posts the message again.
func TestAWebhookThatAcceptedAMessageAsTheDaemonStoppedGetsItOnce(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	must(err)
	defer st.Close()
	for n, d := range map[string]string{"peer": bus.DeliveryPull, "hook": "webhook"} {
		must(st.CreateAgent(context.Background(), bus.Agent{Name: n, TokenHash: bus.HashToken(n), Delivery: d, CreatedAt: time.Now()}))
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &receiver{}
	for life := range 2 {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		r.then = stop
		b := bus.New(st, quiet, r)
		if life == 0 {
			_, err := b.Send(ctx, "peer", bus.SendInput{To: "hook", Content: "once"})
			must(err)
		}
		b.RunDelivery(ctx)
		stop()
	}
	if n := r.got.Load(); n != 1 {
		t.Errorf("posted %d times", n)
	}
}

// 1. A message is handed to the conversation and confirmed. 2. The
// conversation dies before its model reads it. 3. It comes back without it.
// The sender should hear that, and the receipt shouldn't say delivered.
func TestAMessageAConversationDiedBeforeReadingIsntCalledDelivered(t *testing.T) {
	w, h := newSmall(t), &screen{shown: map[string]int{}}
	_, err := w.b.Send(context.Background(), "peer", bus.SendInput{To: "claude/s1", Content: "unread", Priority: "p1"})
	must(err)
	stop := w.bridge(h)
	eventually(t, "handed over", func() bool { return h.total() == 1 && confirmed(w) })
	stop() // the conversation and its bridge die together, with the frame unread
	back := &screen{shown: map[string]int{}}
	w.skip.Store(int64(client.Lease + time.Second))
	defer w.bridge(back)()
	time.Sleep(time.Second)
	notices, err := w.b.Receive(context.Background(), "peer", "", 0)
	must(err)
	if back.total() == 0 && len(notices) == 0 && confirmed(w) {
		t.Error("the message is marked delivered, nobody read it, and the sender wasn't told")
	}
}

// 1. A conversation sends itself a message. 2. Before that arrives, it follows
// up on it. 3. The first message counts as answered and is never shown.
func TestANoteToSelfIsShownEvenAfterAFollowUp(t *testing.T) {
	w, h := newSmall(t), &screen{shown: map[string]int{}}
	first, err := w.b.Send(context.Background(), "claude", bus.SendInput{To: "claude/s1", FromSession: "s1", Content: "first", Priority: "p1"})
	must(err)
	_, err = w.b.Send(context.Background(), "claude", bus.SendInput{To: "claude/s1", FromSession: "s1", Content: "second", Priority: "p1", InReplyTo: first.ID})
	must(err)
	defer w.bridge(h)()
	eventually(t, "the follow-up shown", func() bool { return h.total() > 0 })
	time.Sleep(500 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shown["first"] != 1 {
		t.Errorf("the first message was shown %d times", h.shown["first"])
	}
}
