//go:build darwin || linux

package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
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

// codexChat is a Codex bridge for chat desk on a real daemon, both on one
// clock that the test moves. Only the codex executable is a stub: it logs each
// start in calls and each queued text in frames. The files refuse and uncertain
// make `codex queue` fail before or after it took the text, and listing is what
// its queue holds; without it, the queue can't be read. turns-N is the same
// for the N latest turns of its thread.
type codexChat struct {
	t     *testing.T
	dir   string
	b     *bus.Bus
	st    *store.SQLite
	s     *Server
	h     *codexHost
	out   *bytes.Buffer
	logs  *bytes.Buffer
	clock atomic.Int64
	nacks atomic.Int32
	// intercept answers a request instead of the daemon if it returns true.
	intercept func(w http.ResponseWriter, r *http.Request) bool
	url       string
}

const codexStub = `#!/bin/sh
echo "$1" >> calls
if [ "$1" = app-server ]; then
  [ -f listing ] || exit 1
  IFS= read -r init
  echo '{"id":1,"result":{}}'
  IFS= read -r ready
  IFS= read -r list
  IFS= read -r reply < listing
  printf '%s\n' "$reply"
  IFS= read -r list || exit 0
  echo turns >> calls
  limit=${list#*\"limit\":}
  IFS= read -r reply < "turns-${limit%%,*}" || exit 1
  printf '%s\n' "$reply"
  exit 0
fi
[ ! -f refuse ] || exit 1
printf '%s\0' "$5" >> frames
[ ! -f uncertain ] || exit 1
`

func newCodexChat(t *testing.T, opts HostOptions) *codexChat {
	t.Helper()
	c := &codexChat{t: t, dir: t.TempDir(), out: &bytes.Buffer{}, logs: &bytes.Buffer{}}
	c.clock.Store(time.Now().UnixNano())
	codexNow = c.now
	t.Cleanup(func() { codexNow = time.Now })
	st, err := store.Open(filepath.Join(c.dir, "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	c.st, c.b = st, bus.New(st, quiet)
	c.b.Now = c.now
	c.b.LoopLimit = -1
	for _, name := range []string{"codex", "peer"} {
		if err := st.CreateAgent(t.Context(), bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-tok"), Delivery: bus.DeliveryPull, CreatedAt: c.now()}); err != nil {
			t.Fatal(err)
		}
	}
	daemon := httpapi.New(c.b, quiet)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/nack") {
			c.nacks.Add(1)
		}
		if c.intercept == nil || !c.intercept(w, r) {
			daemon.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(api.Close)
	c.url = api.URL
	t.Setenv("HOME", c.dir)
	t.Setenv("XDG_CACHE_HOME", c.dir)
	t.Setenv("PATH", c.dir)
	t.Setenv("CODEX_THREAD_ID", "desk")
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	c.stub(codexStub)
	c.s, c.h = c.bridge(opts)
	c.s.syncSession(t.Context(), c.h)
	return c
}

// bridge is another `birdie mcp` process on the same daemon.
func (c *codexChat) bridge(opts HostOptions) (*Server, *codexHost) {
	s := New(client.New(c.url, "codex-tok"), "codex", "test", false, log.New(c.logs, "", 0))
	h := DetectHost("codex", opts).(*codexHost)
	h.fallback = SessionInfo{ID: procID(), Cwd: c.dir, Name: "work"}
	s.host, s.out = h, c.out
	return s, h
}

func (c *codexChat) now() time.Time          { return time.Unix(0, c.clock.Load()) }
func (c *codexChat) advance(d time.Duration) { c.clock.Add(int64(d)) }

func (c *codexChat) stub(script string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "codex"), []byte(script), 0o755); err != nil {
		c.t.Fatal(err)
	}
}

func (c *codexChat) set(name string, on bool) {
	c.t.Helper()
	path := filepath.Join(c.dir, name)
	if !on {
		os.Remove(path)
	} else if err := os.WriteFile(path, nil, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// listing makes texts what Codex's queue holds.
func (c *codexChat) listing(texts ...string) {
	c.t.Helper()
	data := []any{}
	for _, text := range texts {
		data = append(data, map[string]any{"input": []any{map[string]any{"type": "text", "text": text}}})
	}
	raw, _ := json.Marshal(map[string]any{"id": 2, "result": map[string]any{"data": data}})
	if err := os.WriteFile(filepath.Join(c.dir, "listing"), append(raw, '\n'), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// turns makes texts the prompts that opened the latest turns, newest first.
func (c *codexChat) turns(texts ...string) {
	c.t.Helper()
	data := []any{}
	for _, text := range texts {
		data = append(data, map[string]any{"items": []any{
			map[string]any{"type": "userMessage", "content": []any{map[string]any{"type": "text", "text": text}}},
			map[string]any{"type": "agentMessage", "content": "done", "text": "done"},
		}})
	}
	for _, limit := range []int{5, 50} {
		raw, _ := json.Marshal(map[string]any{"id": 21, "result": map[string]any{"data": data[:min(limit, len(data))]}})
		if err := os.WriteFile(filepath.Join(c.dir, fmt.Sprint("turns-", limit)), append(raw, '\n'), 0o600); err != nil {
			c.t.Fatal(err)
		}
	}
}

// lookups is how often the turns were listed.
func (c *codexChat) lookups() int {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "calls"))
	return bytes.Count(raw, []byte("turns\n"))
}

func (c *codexChat) frames() []string {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "frames"))
	return strings.FieldsFunc(string(raw), func(r rune) bool { return r == 0 })
}

func (c *codexChat) processes() int {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "calls"))
	return bytes.Count(raw, []byte("\n"))
}

// send sends mail that is already due: the bus holds new mail for bus.Coalesce.
func (c *codexChat) send(prio, body string) bus.Message {
	c.t.Helper()
	m, err := c.b.Send(c.t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: body, Priority: prio})
	if err != nil {
		c.t.Fatal(err)
	}
	c.advance(bus.Coalesce + time.Second)
	return m
}

// poll is one round of the pump, without its waits.
func (c *codexChat) poll() {
	c.t.Helper()
	ctx := c.t.Context()
	c.s.syncSession(ctx, c.h)
	direct, err := c.s.notifyCodex(ctx, c.h, "desk", c.s.convNow())
	if err != nil {
		c.t.Fatal(err)
	}
	b := c.s.newBatch(ctx)
	if len(direct) == 0 {
		return
	}
	shown, returned, err := c.h.pushClaim(ctx, "desk", bus.Turn, direct)
	if err != nil {
		returned = direct
	}
	for _, m := range shown {
		c.s.remember(m, c.s.convNow())
		b.ack(m)
	}
	for _, m := range returned {
		b.nack(m)
	}
}

// call makes a tool call and returns the text of its answer.
func (c *codexChat) call(s *Server, params string) (text string, isErr bool) {
	c.t.Helper()
	var out bytes.Buffer
	old := s.out
	s.out = &out
	s.handle(c.t.Context(), request{ID: json.RawMessage("1"), Method: "tools/call", Params: json.RawMessage(params)})
	s.out = old
	var resp struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Result.Content) != 1 {
		c.t.Fatalf("no answer: %v %s", err, out.Bytes())
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

const readInbox = `{"name":"check_inbox","arguments":{}}`

func (c *codexChat) want(m bus.Message, status string) {
	c.t.Helper()
	got, err := c.st.GetMessage(c.t.Context(), m.ID)
	if err != nil || got.Status != status {
		c.t.Fatalf("%s is %s (%v), want %s", m.ID, got.Status, err, status)
	}
}

func TestThePauseDoublesFromThreeSecondsToAnHour(t *testing.T) {
	now := time.Now()
	codexNow = func() time.Time { return now }
	defer func() { codexNow = time.Now }()
	var b backoff
	for _, want := range []time.Duration{3 * time.Second, 6 * time.Second, 12 * time.Second} {
		if b = b.failed(longPause); b.until.Sub(now) != want || b.over() {
			t.Fatalf("pause of %s, want %s", b.until.Sub(now), want)
		}
	}
	for range 20 {
		b = b.failed(longPause)
	}
	if b.wait != time.Hour {
		t.Fatalf("longest pause is %s", b.wait)
	}
	if u := b.failed(urgentPause); u.wait != 5*time.Minute {
		t.Fatalf("longest pause of a p0 is %s", u.wait)
	}
	now = now.Add(time.Hour)
	if !b.over() {
		t.Fatal("the pause doesn't end")
	}
}

// Through the real pump: Codex has the p0, but `codex queue` said it failed.
func TestAP0ThatCodexTookBeforeFailingIsQueuedOnce(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("uncertain", true)
	c.listing()
	m := c.send("p0", "stop")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.s.pump(ctx) }()
	defer func() { cancel(); <-done }()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for limit := time.Now().Add(loadedMacWait); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(limit) {
				t.Fatal("timed out waiting for " + what)
			}
		}
	}
	wait("the first try", func() bool {
		failed, _ := c.h.urgentState(m.ID) // its pause must start before the clock moves on
		return failed && len(c.frames()) == 1
	})
	c.listing("something else", c.frames()[0])
	c.advance(4 * time.Second)
	wait("the handover", func() bool { return status(t, c.st, m.ID) == bus.StatusDelivered })
	if got := c.frames(); len(got) != 1 {
		t.Fatalf("queued %d times", len(got))
	}
}

func TestAP0IsTriedAgainAfterItsPauseIfCodexDoesntHaveIt(t *testing.T) {
	for _, readable := range []bool{true, false} { // the queue lacks it, or can't be read
		c := newCodexChat(t, HostOptions{})
		c.set("refuse", true)
		if readable {
			c.listing("another message")
		}
		m := c.send("p0", "stop")
		c.poll()
		c.set("refuse", false)
		c.poll()
		if len(c.frames()) != 0 {
			t.Fatal("tried again during the pause")
		}
		c.advance(3 * time.Second)
		c.poll()
		if got := c.frames(); len(got) != 1 || !strings.Contains(got[0], m.ID) {
			t.Fatalf("not tried again: %q", got)
		}
		c.want(m, bus.StatusDelivered)
	}
}

// New mail makes the bus hold everything for a moment, and the p0 with it.
func TestAFailedP0IsStillLookedUpAfterTheBusHeldItBack(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("uncertain", true)
	c.listing()
	m := c.send("p0", "stop")
	c.poll()
	c.listing(c.frames()[0])
	c.advance(3 * time.Second) // its pause is over
	c.send("p1", "result")
	c.advance(-bus.Coalesce)
	c.poll()
	c.want(m, bus.StatusQueued)
	c.advance(bus.Coalesce)
	c.poll()
	c.want(m, bus.StatusDelivered)
	for _, frame := range c.frames()[1:] {
		if strings.Contains(frame, m.ID) {
			t.Fatal("queued twice")
		}
	}
}

func TestAReminderThatCodexTookBeforeFailingIsQueuedOnce(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("uncertain", true)
	c.listing()
	m := c.send("p1", "result")
	c.poll()
	c.listing(c.h.notice())
	for range 20 {
		c.advance(3 * time.Second)
		c.poll()
	}
	if got := c.frames(); len(got) != 1 {
		t.Fatalf("%d reminders", len(got))
	}
	c.want(m, bus.StatusQueued)
}

func TestARefusingCodexIsStartedLessAndLessOften(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("refuse", true)
	c.listing()
	c.send("p1", "result")
	c.send("", "unranked")
	for start := c.now(); c.now().Sub(start) < 10*time.Minute; c.advance(3 * time.Second) {
		c.poll()
	}
	// Tries at 0, 3, 9, 21, 45, 93, 189 and 381 s, each a queue check and a queue.
	if got := c.processes(); got < 10 || got > 16 {
		t.Fatalf("%d codex processes in 10 minutes", got)
	}
	// Mail is claimed for each try, and never during a pause.
	if got := c.nacks.Load(); got > 16 {
		t.Fatalf("mail was taken and given back %d times", got)
	}
	c.set("refuse", false)
	c.advance(time.Hour)
	c.poll()
	if len(c.frames()) != 1 {
		t.Fatal("no reminder once Codex works again")
	}
}

func TestANewP0DoesntWaitForAnotherOnesPause(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("refuse", true)
	c.listing()
	old := c.send("p0", "first")
	for range 5 { // a long pause by now
		c.poll()
		c.advance(50 * time.Second)
	}
	c.poll()
	c.set("refuse", false)
	c.poll()
	if len(c.frames()) != 0 {
		t.Fatal("the first p0 has no pause")
	}
	fresh := c.send("p0", "second")
	c.poll()
	if got := c.frames(); len(got) != 1 || !strings.Contains(got[0], fresh.ID) || strings.Contains(got[0], old.ID) {
		t.Fatalf("want only the new p0, got %q", got)
	}
	c.want(fresh, bus.StatusDelivered)
	c.want(old, bus.StatusQueued)
	c.poll() // Codex works, so the first one is due as well
	c.want(old, bus.StatusDelivered)
	// The bus counts new mail at once but hands it out only after a moment.
	for range 3 {
		c.h.failed()
	}
	fresh = c.send("p0", "third")
	c.advance(-bus.Coalesce)
	c.poll()
	c.want(fresh, bus.StatusQueued)
	c.advance(bus.Coalesce - time.Second)
	c.poll()
	c.want(fresh, bus.StatusDelivered)
}

func TestAFailedP0GoesOutOnceCodexWorks(t *testing.T) {
	refused := func(t *testing.T) (*codexChat, bus.Message) {
		c := newCodexChat(t, HostOptions{})
		c.set("refuse", true)
		c.listing()
		m := c.send("p0", "first")
		for range 12 {
			c.poll()
			c.advance(time.Hour)
		}
		c.poll()
		c.set("refuse", false)
		return c, m
	}
	t.Run("after a new p0", func(t *testing.T) {
		c, old := refused(t)
		fresh := c.send("p0", "second")
		c.poll()
		c.want(fresh, bus.StatusDelivered)
		c.advance(10 * time.Second)
		c.poll()
		c.want(old, bus.StatusDelivered)
	})
	t.Run("after a reminder", func(t *testing.T) {
		c, old := refused(t)
		if err := c.h.queue(t.Context(), "desk", c.h.notice()); err != nil {
			t.Fatal(err)
		}
		c.poll()
		c.want(old, bus.StatusDelivered)
	})
	t.Run("alone", func(t *testing.T) {
		c, old := refused(t)
		c.advance(5 * time.Minute)
		c.poll()
		c.want(old, bus.StatusDelivered)
	})
}

// An idle chat starts a queued p0 at once, which takes it off the queue.
func TestAP0ThatAnIdleChatStartedIsntQueuedAgain(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("uncertain", true)
	c.listing()
	c.turns("an older prompt")
	m := c.send("p0", "stop")
	c.poll()
	if c.lookups() != 0 {
		t.Fatal("listed the turns before anything failed")
	}
	c.turns("later 1", "later 2", "later 3", "later 4", "later 5", c.frames()[0])
	c.advance(time.Minute)
	c.poll()
	c.want(m, bus.StatusDelivered)
	if n := len(c.frames()); n != 1 || c.lookups() != 1 {
		t.Fatalf("queued %d times, turns listed %d times", n, c.lookups())
	}
	// A turn that only mentions it isn't the delivery.
	m = c.send("p0", "stop again")
	c.poll()
	c.turns("about " + m.ID)
	c.advance(time.Minute)
	c.set("uncertain", false)
	c.poll()
	if n := len(c.frames()); n != 3 || c.lookups() != 2 {
		t.Fatalf("queued %d times, turns listed %d times", n, c.lookups())
	}
}

// Looking for a p0 that failed takes time, and a new one must not wait for it.
func TestANewP0GoesOutBeforeFailedOnesAreChecked(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.set("refuse", true)
	c.listing()
	c.turns("a prompt")
	var old []bus.Message
	for i := range 3 {
		old = append(old, c.send("p0", fmt.Sprint("old ", i)))
		c.poll()
	}
	c.set("refuse", false)
	c.advance(5 * time.Minute)
	c.s.syncSession(t.Context(), c.h)
	fresh := c.send("p0", "new")
	checked := c.lookups()
	c.poll()
	c.want(fresh, bus.StatusDelivered)
	if n := c.lookups() - checked; n != 0 {
		t.Fatalf("%d checks came before it", n)
	}
	for i := range old {
		c.poll()
		if n := c.lookups() - checked; n != i+1 {
			t.Fatalf("%d checks after %d polls", n, i+1)
		}
	}
	for _, m := range old {
		c.want(m, bus.StatusDelivered)
	}
	if n := len(c.frames()); n != 4 {
		t.Fatalf("queued %d times", n)
	}
}

// A user can interrupt a read. That uses up the reminder but isn't a failure.
func TestInterruptedReadsDontSilenceReminders(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.listing()
	c.send("p1", "first")
	c.poll()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 10 {
		c.s.handle(ctx, request{ID: json.RawMessage("1"), Method: "tools/call", Params: json.RawMessage(readInbox)})
	}
	c.poll()
	if n := len(c.frames()); n != 2 {
		t.Fatalf("%d reminders", n)
	}
}

func TestABusyAnswerBringsAnotherReminder(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.listing()
	c.send("p1", "result")
	c.poll()
	c.h.inboxMu.Lock()
	text, isErr := c.call(c.s, readInbox)
	c.h.inboxMu.Unlock()
	if !isErr || !strings.Contains(text, "busy") {
		t.Fatal(text)
	}
	c.poll()
	c.poll()
	if n := len(c.frames()); n != 2 {
		t.Fatalf("%d reminders", n)
	}
}

// A daemon from before the urgent count leaves it out.
func TestANewP0IsTriedAtOnceOnAnOldDaemon(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/unread" {
			return false
		}
		io.WriteString(w, `{"unread":1}`)
		return true
	}
	c.listing()
	c.h.failed()
	for range 2 {
		m := c.send("p0", "stop")
		c.h.failed()
		c.poll()
		c.want(m, bus.StatusDelivered)
	}
}

func TestFailedReadsDontEachBringAReminder(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.listing()
	broken := true
	c.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if broken && r.URL.Path == "/v1/inbox" && r.URL.Query().Get("push") == "" {
			http.Error(w, `{"error":"broken"}`, http.StatusInternalServerError)
			return true
		}
		return false
	}
	m := c.send("p1", "result")
	c.poll()
	start := c.now()
	for range 5 {
		if _, isErr := c.call(c.s, readInbox); !isErr {
			t.Fatal("the read worked")
		}
		c.poll()
	}
	for c.now().Sub(start) < 47*time.Second {
		c.advance(3 * time.Second)
		if c.now().Sub(start) < 48*time.Second {
			c.poll()
		}
	}
	if got := len(c.frames()); got != 1 {
		t.Fatalf("%d reminders for five failed reads", got)
	}
	c.advance(3 * time.Second)
	c.poll()
	if got := len(c.frames()); got != 2 {
		t.Fatalf("%d reminders after the pause, want another one", got)
	}
	broken = false
	if text, _ := c.call(c.s, readInbox); !strings.Contains(text, m.ID) {
		t.Fatal(text)
	}
	c.want(m, bus.StatusDelivered)
	c.send("p1", "next")
	c.poll()
	if got := len(c.frames()); got != 3 {
		t.Fatal("a read that worked didn't end the pause")
	}
	c.call(c.s, readInbox)
	c.set("refuse", true)
	c.send("p1", "last")
	c.poll()
	c.set("refuse", false)
	c.advance(3 * time.Second)
	c.poll()
	if got := len(c.frames()); got != 4 {
		t.Fatal("the next pause doesn't start at 3 seconds")
	}
}

func TestAFailingQueueCheckIsLoggedOncePerReason(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	check := func(times int) {
		t.Helper()
		for range times {
			c.s.inspectQueue(t.Context(), c.h, "desk", nil, false, "")
		}
	}
	logged := func(want int, text string) {
		t.Helper()
		if got := strings.Count(c.logs.String(), text); got != want {
			t.Fatalf("%q logged %d times, want %d:\n%s", text, got, want, c.logs)
		}
	}
	check(3)
	logged(1, "initialize got no usable answer")
	c.listing()
	check(1)
	c.set("listing", false)
	check(2)
	logged(2, "initialize got no usable answer")
	if err := os.WriteFile(filepath.Join(c.dir, "listing"), []byte(`{"id":2,"error":{"code":-32601,"message":"secret text"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(2)
	logged(1, "thread/queue/list got error -32601")
	logged(0, "secret text")
	logged(3, "Codex queue check")
}

func TestAReminderStuckInTheQueueIsLoggedOnceAndNotRepeated(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.listing()
	c.send("p1", "result")
	c.poll()
	c.listing(c.h.notice())
	for range 5 {
		c.advance(61 * time.Minute)
		c.poll()
	}
	if got := len(c.frames()); got != 1 {
		t.Fatalf("%d reminders", got)
	}
	if got := strings.Count(c.logs.String(), "over an hour"); got != 1 {
		t.Fatalf("logged %d times:\n%s", got, c.logs)
	}
}

func TestAChildThatKeepsCodexsOutputOpenHoldsNothingUp(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.stub("#!/bin/sh\necho \"$1\" >> calls\n/bin/sleep 30 &\n[ \"$1\" = queue ] || exit 1\nprintf '%s\\0' \"$5\" >> frames\n")
	c.send("p1", "result")
	start := time.Now()
	c.poll()
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("held for %s", took)
	}
	// It did take the reminder, so that isn't a failure.
	if c.h.pending != "desk" || len(c.frames()) != 1 {
		t.Fatalf("pending %q, %d reminders", c.h.pending, len(c.frames()))
	}
}

func TestCheckInboxEndsWhenTheBusIsSilentOrTheInboxBusy(t *testing.T) {
	t.Run("silent bus", func(t *testing.T) {
		c := newCodexChat(t, HostOptions{})
		m := c.send("p1", "result")
		c.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/v1/inbox" {
				return false
			}
			<-r.Context().Done()
			return true
		}
		start := time.Now()
		_, isErr := c.call(c.s, readInbox)
		if took := time.Since(start); !isErr || took > 15*time.Second {
			t.Fatalf("error %v after %s", isErr, took)
		}
		c.want(m, bus.StatusQueued)
	})
	t.Run("busy", func(t *testing.T) {
		c := newCodexChat(t, HostOptions{})
		m := c.send("p1", "result")
		c.h.inboxMu.Lock()
		defer c.h.inboxMu.Unlock()
		start := time.Now()
		text, isErr := c.call(c.s, readInbox)
		if took := time.Since(start); !isErr || took > 10*time.Second || !strings.Contains(text, "busy") {
			t.Fatalf("%q after %s", text, took)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start = time.Now()
		if c.h.lockInbox(ctx) || time.Since(start) > time.Second {
			t.Fatal("outlasted its call")
		}
		c.want(m, bus.StatusQueued)
	})
}

// The switch can come between the check at the start of a read and its answer.
func TestAReadIsGivenBackWhenTheConversationChangesDuringIt(t *testing.T) {
	for _, noPush := range []bool{false, true} {
		t.Run(fmt.Sprint("no push ", noPush), func(t *testing.T) {
			c := newCodexChat(t, HostOptions{NoPush: noPush})
			m := c.send("p1", "for the first conversation")
			switched := false
			c.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v1/inbox" && !switched {
					switched = true
					c.h.Observe(json.RawMessage(`{"threadId":"desk2"}`))
					c.s.syncSession(context.Background(), c.h)
				}
				return false
			}
			text, isErr := c.call(c.s, `{"name":"check_inbox","arguments":{}}`)
			if !switched || !isErr || !strings.Contains(text, "conversation changed") || strings.Contains(text, m.ID) {
				t.Fatalf("switched %v, error %v: %s", switched, isErr, text)
			}
			c.want(m, bus.StatusQueued)
		})
	}
}

// longPause makes Codex refuse until the next try is an hour away.
func (c *codexChat) longPause() {
	c.t.Helper()
	c.listing()
	c.set("refuse", true)
	for range 12 {
		c.poll()
		c.advance(time.Hour)
	}
	c.poll()
	c.set("refuse", false)
	if !c.h.paused() || len(c.frames()) != 0 {
		c.t.Fatal("no pause")
	}
}

// Mail read with wait_for_reply says as much as a read with check_inbox: the
// next letter brings its reminder at once, not after what is left of an hour.
func TestTheNextLetterIsRemindedAtOnceAfterWaitForReplyReadTheMail(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	m := c.send("p1", "the answer")
	c.longPause()
	if a := c.page(fmt.Sprintf(`{"name":"wait_for_reply","arguments":{"thread_id":%q,"timeout_seconds":5}}`, m.ThreadID)); len(a.Messages) != 1 || a.Messages[0].ID != m.ID {
		t.Fatalf("read %+v", a.Messages)
	}
	c.want(m, bus.StatusDelivered)
	c.send("p1", "the next letter")
	c.poll()
	if got := c.frames(); len(got) != 1 || got[0] != c.h.notice() {
		t.Fatalf("want one reminder, got %q", got)
	}
}

// The pump can take the answer first and hand it to the wait.
func TestAWaitThatGetsItsAnswerFromThePumpEndsThePause(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.send("p1", "on another thread")
	c.longPause()
	m := bus.Message{ID: "msg_a", ThreadID: "thr", Content: "the answer"}
	done := make(chan []bus.Message, 1)
	go func() {
		_, took, _ := c.s.waitForReply(t.Context(), m.ThreadID, 10*time.Second, true, c.s.convNow())
		done <- took
	}()
	for deadline := time.Now().Add(5 * time.Second); !c.s.route(m); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no wait")
		}
	}
	if took := <-done; len(took) != 1 || took[0].ID != m.ID {
		t.Fatalf("took %+v", took)
	}
	if c.h.paused() {
		t.Fatal("still paused")
	}
}

func TestAWaitThatReadNoMailLeavesThePause(t *testing.T) {
	for _, tc := range []struct {
		name           string
		pushed, broken bool
	}{
		{name: "nothing came"},
		{name: "only what was pushed before", pushed: true},
		{name: "the read failed", broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCodexChat(t, HostOptions{})
			c.send("p1", "on another thread")
			c.longPause()
			if tc.pushed {
				c.s.remember(bus.Message{ID: "msg_a", ThreadID: "thr", Content: "pushed"}, c.s.convNow())
			}
			c.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if tc.broken && r.URL.Path == "/v1/inbox" {
					http.Error(w, `{"error":"broken"}`, http.StatusInternalServerError)
					return true
				}
				return false
			}
			text, isErr := c.call(c.s, `{"name":"wait_for_reply","arguments":{"thread_id":"thr","timeout_seconds":0.2}}`)
			if isErr != tc.broken || strings.Contains(text, "msg_a") != tc.pushed {
				t.Fatal(text)
			}
			if !c.h.paused() {
				t.Fatal("the pause ended")
			}
		})
	}
}

// Someone else can read an urgent letter just before a p0 comes.
func TestANewP0IsNoticedWhenItTakesTheLastUrgentLettersPlace(t *testing.T) {
	for _, prio := range []string{"p1", "p0"} {
		t.Run(prio, func(t *testing.T) {
			c := newCodexChat(t, HostOptions{})
			old := c.send(prio, "old")
			c.send("p3", "an update")
			c.longPause()
			// What failed isn't new, so nothing is claimed for it.
			before := c.nacks.Load()
			for range 3 {
				c.poll()
			}
			if n := c.nacks.Load() - before; n != 0 {
				t.Fatalf("mail was taken and given back %d times in the pause", n)
			}
			if msgs, err := c.b.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "codex", Session: "desk", Thread: old.ThreadID}); err != nil || len(msgs) != 1 {
				t.Fatal(msgs, err)
			}
			fresh := c.send("p0", "stop")
			c.poll()
			c.want(fresh, bus.StatusDelivered)
		})
	}
}

// The service hands out at most 300 messages at once. A p0 behind them hasn't
// been read, and must still be looked for in Codex's queue before a second try.
func TestAFailedP0BehindAFullClaimIsQueuedOnce(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	var older []bus.Message
	for i := range 300 {
		m, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: fmt.Sprint("older ", i), Priority: "p0"})
		if err != nil {
			t.Fatal(err)
		}
		older = append(older, m)
	}
	for range 6 { // another reader has them for now
		if msgs, err := c.b.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "codex", Session: "desk", Lease: time.Hour}); err != nil || len(msgs) != 50 {
			t.Fatal(len(msgs), err)
		}
	}
	c.set("uncertain", true)
	c.listing()
	m := c.send("p0", "stop")
	c.poll()
	c.listing(c.frames()[0])
	for _, m := range older {
		if err := c.b.Nack(t.Context(), "codex", m.ID); err != nil {
			t.Fatal(err)
		}
	}
	c.set("uncertain", false)
	c.advance(time.Minute)
	for range 10 {
		c.poll()
	}
	c.want(m, bus.StatusDelivered)
	if n := strings.Count(strings.Join(c.frames(), ""), messageHeader(m)); n != 1 {
		t.Fatalf("queued %d times", n)
	}
}

// A claim that has other mail too, or all the urgent mail there is, wasn't cut.
func TestAFailedP0ThatWasReadElsewhereIsForgotten(t *testing.T) {
	for name, after := range map[string]time.Duration{"in the pause": 10 * time.Minute, "after it, with other mail": time.Hour} {
		t.Run(name, func(t *testing.T) {
			c := newCodexChat(t, HostOptions{})
			m := c.send("p0", "stop")
			c.longPause()
			if msgs, err := c.b.ReceiveFor(t.Context(), bus.ReceiveInput{Agent: "codex", Session: "desk", Thread: m.ThreadID}); err != nil || len(msgs) != 1 {
				t.Fatal(msgs, err)
			}
			c.advance(after)
			c.s.syncSession(t.Context(), c.h)
			c.send("p0", "another")
			if !c.h.paused() {
				c.send("p1", "result")
			}
			c.poll()
			if failed, _ := c.h.urgentState(m.ID); failed {
				t.Fatal("still waiting to try it again")
			}
		})
	}
}
