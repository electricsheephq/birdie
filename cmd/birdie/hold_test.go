package main

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/httpapi"
	"birdie/internal/store"
)

func TestSessionHoldAcceptsDurationClockAndOneRunningSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	db := filepath.Join(t.TempDir(), "bus.db")
	t.Setenv("BIRDIE_DB", db)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, logger)
	api := httptest.NewServer(httpapi.New(b, logger))
	defer api.Close()
	t.Setenv("BIRDIE_URL", api.URL)
	token := "claude-test-token"
	if err := os.MkdirAll(tokenDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokenDir(), "claude"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAgent(t.Context(), bus.Agent{Name: "claude", TokenHash: bus.HashToken(token), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	report := func(id, name string) {
		t.Helper()
		if err := b.ReportSession(t.Context(), "claude", id, bus.SessionInput{Name: name, Tier: bus.TierPush}); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		t.Helper()
		return runTriageSession(t, append([]string{"hold"}, args...)...)
	}
	check := func(want string, args ...string) {
		t.Helper()
		out, err := run(args...)
		if err != nil || out != want {
			t.Fatalf("%v = %q, %v; want %q", args, out, err, want)
		}
	}
	if _, err := run("claude"); err == nil || !strings.Contains(err.Error(), "claude has no running session") ||
		!strings.Contains(err.Error(), "birdie session list --all") {
		t.Errorf("no running session: %v", err)
	}
	report("s1", "api")
	check("claude/api#s1: no hold", "claude")
	for _, duration := range []string{"45m", "12h"} {
		out, err := run("claude", duration)
		if err != nil || !strings.HasPrefix(out, "claude/api#s1: inbox held until ") {
			t.Fatalf("%s: %q, %v", duration, out, err)
		}
		check(out, "claude/s1")
	}
	at := time.Now().Add(45 * time.Minute).Local().Format("15:04")
	check("claude/api#s1: inbox held until "+at+" (local)", "claude/api#s1", at)
	check("claude/api#s1: no hold", "claude/api", "clear")
	check("claude/api#s1: no hold", "claude")
	for input, want := range map[string]string{"12h1m": "12 hours", "0s": "future", "-1m": "future", "garbage": "HH:MM"} {
		if out, err := run("claude", input); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %q, %v; want %q", input, out, err, want)
		}
	}
	report("s2", "worker")
	if _, err := run("claude", "45m"); err == nil || !strings.Contains(err.Error(), "claude/api#s1") || !strings.Contains(err.Error(), "claude/worker#s2") {
		t.Fatalf("ambiguous address: %v", err)
	}
	if err := session(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "hold ADDRESS") {
		t.Fatalf("session usage: %v", err)
	}
	if !strings.Contains(usage, "birdie session hold ADDRESS") {
		t.Fatal("top-level usage omits session hold")
	}
}
