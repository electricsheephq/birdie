package mcpserver

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/httpapi"
	"birdie/internal/store"
)

func TestDefaultCodexReadsTheInboxWhenNotified(t *testing.T) {
	srv, st, m, out := bridge(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CODEX_THREAD_ID", "s1")
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	srv.host = DetectHost("codex", HostOptions{})
	srv.handle(context.Background(), checkInbox)
	if !bytes.Contains(out.Bytes(), []byte(m.ID)) || status(t, st, m.ID) != bus.StatusDelivered {
		t.Fatalf("inbox read failed: %s", out)
	}
}

// A real daemon and controllable clock. Only the Codex queue executable is stubbed.
func TestCodexOneReminderUntilRead(t *testing.T) {
	for _, name := range []string{"birdie", "shared_bus"} {
		t.Run(name, func(t *testing.T) { testCodexOneReminder(t, name) })
	}
}
func testCodexOneReminder(t *testing.T, server string) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, logger)
	now := time.Now()
	b.Now = func() time.Time { return now }
	b.LoopLimit = -1
	for _, n := range []string{"codex", "peer"} {
		if err := st.CreateAgent(ctx, bus.Agent{Name: n, TokenHash: bus.HashToken(n + "-test"), Delivery: bus.DeliveryPull, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	api := httptest.NewServer(httpapi.New(b, logger))
	defer api.Close()
	t.Setenv("PATH", dir)
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	t.Setenv("CODEX_THREAD_ID", "desk")
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(`#!/bin/sh
[ "$1 $2 $3 $4" = "queue --thread desk --message" ] || exit 2
[ ! -f fail ] || exit 1
printf '%s\n' "$5" >> frames
`), 0755); err != nil {
		t.Fatal(err)
	}
	s := New(client.New(api.URL, "codex-test"), "codex", "test", false, log.New(io.Discard, "", 0))
	h := DetectHost("codex", HostOptions{ServerName: server}).(*codexHost)
	h.fallback = SessionInfo{Cwd: dir, Name: "desk", ActiveAt: now}
	s.host = h
	var out bytes.Buffer
	s.out = &out
	sync := func() {
		h.fallback.ActiveAt = now
		s.syncSession(ctx, h)
	}
	sync()
	send := func(prio, body string) bus.Message {
		t.Helper()
		m, err := b.Send(ctx, "peer", bus.SendInput{To: "codex/desk", Content: body, Priority: prio})
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(4 * time.Second)
		return m
	}
	poll := func(count int) []bus.Message {
		t.Helper()
		sync()
		direct, err := s.notifyCodex(ctx, h, "desk", s.convNow())
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "frames"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if string(data) != strings.Repeat(h.notice()+"\n", count) {
			t.Fatalf("wanted %d reminders, got %q", count, data)
		}
		return direct
	}
	first := send("p3", "deferred")
	poll(0)
	now = now.Add(bus.DigestEvery)
	fail := filepath.Join(dir, "fail")
	if err := os.WriteFile(fail, nil, 0600); err != nil {
		t.Fatal(err)
	}
	poll(0)
	if got := status(t, st, first.ID); got != bus.StatusQueued {
		t.Fatal(got)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	poll(1)
	batch := []bus.Message{first}
	for _, prio := range []string{"p1", "p1", "p3"} {
		now = now.Add(time.Minute)
		sync()
		batch = append(batch, send(prio, "later"))
		if len(poll(1)) != 0 {
			t.Fatal("ordinary mail pushed")
		}
	}
	critical := send("p0", "stop")
	direct := poll(1)
	if len(direct) != 1 || direct[0].ID != critical.ID {
		t.Fatalf("urgent bypass: %v", direct)
	}
	s.newBatch(ctx).ack(direct[0])
	for _, m := range batch {
		if got := status(t, st, m.ID); got != bus.StatusQueued {
			t.Fatalf("before read %s: %s", m.ID, got)
		}
	}
	s.handle(ctx, checkInbox)
	for _, m := range batch {
		if strings.Count(out.String(), m.ID) != 1 || status(t, st, m.ID) != bus.StatusDelivered {
			t.Fatalf("missing or duplicated %s in %s", m.ID, out.String())
		}
	}
	out.Reset()
	s.handle(ctx, checkInbox)
	if strings.Contains(out.String(), first.ID) {
		t.Fatal("duplicate delivery")
	}
	if err := st.SetSessionPullOnly(ctx, "codex", "desk", true); err != nil {
		t.Fatal(err)
	}
	last := send("p1", "next")
	poll(1)
	if err := st.SetSessionPullOnly(ctx, "codex", "desk", false); err != nil {
		t.Fatal(err)
	}
	poll(2)
	if _, err := s.notifyCodex(ctx, h, "wrong", s.convNow()); err != ErrOtherConversation {
		t.Fatalf("stale session: %v", err)
	}
	if got := status(t, st, last.ID); got != bus.StatusQueued {
		t.Fatal(got)
	}
	s.handle(ctx, checkInbox)
	if !strings.Contains(out.String(), last.ID) {
		t.Fatal("later wave lost")
	}

	// A bridge restart loses the reminder latch but cannot consume mail.
	pending := send("p1", "still waiting")
	poll(3)
	h = DetectHost("codex", HostOptions{ServerName: server}).(*codexHost)
	h.fallback = SessionInfo{Cwd: dir, Name: "desk", ActiveAt: now}
	s.host = h
	poll(4)
	if status(t, st, pending.ID) != bus.StatusQueued {
		t.Fatal("restart consumed mail")
	}
	out.Reset()
	s.handle(ctx, checkInbox)
	if strings.Count(out.String(), pending.ID) != 1 {
		t.Fatal("recovery did not return pending mail once")
	}

	// An explicit inbox read owns the claim. A notification tick racing
	// that read must not steal a message or queue an extra wakeup.
	next := send("p1", "concurrent")
	h.inboxMu.Lock()
	poll(4)
	h.inboxMu.Unlock()
	out.Reset()
	s.handle(ctx, checkInbox)
	if !strings.Contains(out.String(), next.ID) {
		t.Fatal("inbox fetch lost to notification")
	}
	poll(4)

	// An interrupted turn can lose a reminder without ever calling the tool.
	lost := send("p1", "missed reminder")
	poll(5)
	h.pendingAt = time.Now().Add(-59 * time.Minute)
	poll(5)
	h.pendingAt = time.Now().Add(-time.Hour)
	poll(6)
	poll(6)
	if status(t, st, lost.ID) != bus.StatusQueued {
		t.Fatal("retry consumed unread mail")
	}
	s.handle(ctx, checkInbox)
	poll(6)
	h.pendingAt = time.Now().Add(-time.Hour)
	poll(6)
}

func TestFailedCodexInboxReadAllowsAnotherReminder(t *testing.T) {
	s, st, m, _ := bridge(t)
	t.Setenv("CODEX_THREAD_ID", "s1")
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	h := DetectHost("codex", HostOptions{}).(*codexHost)
	s.host = h
	s.syncSession(t.Context(), h)
	h.pending = "s1"
	h.pendingAt = time.Now()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	s.handle(canceled, checkInbox)
	if h.pending != "" || status(t, st, m.ID) != bus.StatusQueued {
		t.Fatalf("after failed read: pending=%q mail=%v", h.pending, status(t, st, m.ID))
	}
	s.handle(t.Context(), checkInbox)
	if status(t, st, m.ID) != bus.StatusDelivered {
		t.Fatal("delivery failed after retry")
	}
}

func TestCodexNotifyDoesNotOverridePullOrExplicitPush(t *testing.T) {
	t.Setenv("BIRDIE_CODEX_DELIVERY", "")
	if notifyHost(DetectHost("codex", HostOptions{})) == nil {
		t.Fatal("missing default")
	}
	if notifyHost(DetectHost("codex", HostOptions{NoPush: true})) != nil {
		t.Fatal("pull got reminders")
	}
	for _, name := range []string{"claude", "grok", "hermes"} {
		if notifyHost(DetectHost(name, HostOptions{})) != nil {
			t.Fatal(name)
		}
	}
	t.Setenv("BIRDIE_CODEX_DELIVERY", "push")
	if notifyHost(DetectHost("codex", HostOptions{})) != nil {
		t.Fatal("inline push got reminders")
	}
}
