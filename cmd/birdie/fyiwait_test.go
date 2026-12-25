package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestSessionFYIWaitSetsReadsAndTurnsOffAgentAndNamedSettings(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	t.Setenv("BIRDIE_DB", path)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateAgent(ctx, bus.Agent{Name: "claude", Delivery: bus.DeliveryPull}); err != nil {
		t.Fatal(err)
	}
	if err := bus.New(st, nil).ReportSession(ctx, "claude", "a1b2", bus.SessionInput{Name: "api", Tier: bus.TierPush}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ target, set, want string }{
		{"claude", "", "off"},
		{"claude", "3h", "3h0m0s"},
		{"claude/api", "", "3h0m0s"},
		{"claude/api", "90m", "1h30m0s"},
		{"claude/api#a1b2", "", "1h30m0s"},
		{"claude/api", "off", "off"},
		{"claude", "", "3h0m0s"},
		{"claude/api", "inherit", "3h0m0s"},
		{"claude", "off", "off"},
		{"claude/api", "", "off"},
	} {
		args := []string{"fyi-wait", tc.target}
		if tc.set != "" {
			args = append(args, tc.set)
		}
		out, err := runTriageSession(t, args...)
		name, _, _ := strings.Cut(tc.target, "#")
		first, rest, _ := strings.Cut(out, "\n")
		if err != nil || first != name+": fyi wait is "+tc.want {
			t.Fatalf("%v = %q, %v; want %s", args, out, err, tc.want)
		}
		if name == "claude/api" && !strings.Contains(rest, "covers: claude/api#a1b2 (running)") {
			t.Errorf("%v doesn't name the session it covers: %q", args, out)
		}
	}
	for _, value := range []string{"59m", "12h1m", "0", "-2h", "on", "soon", "inherit"} {
		if out, err := runTriageSession(t, "fyi-wait", "claude", value); err == nil {
			t.Errorf("fyi-wait claude %s = %q, want an error", value, out)
		}
	}
	if a, err := st.GetAgent(ctx, "claude"); err != nil || a.Config["fyi_wait"] != "off" || a.Config["fyi_wait:api"] != "" {
		t.Errorf("stored settings: %v, %v", a.Config, err)
	}
}
