package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestSessionTriageSetsReadsAndTurnsOffAgentAndNamedSettings(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "bus.db")
	t.Setenv("BIRDIE_DB", path)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateAgent(ctx, bus.Agent{Name: "claude", Delivery: bus.DeliveryPull}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target, set, want string
	}{
		{"claude", "", "off"},
		{"claude", "on", "on"},
		{"claude/api", "", "on"},
		{"claude/api", "off", "off"},
		{"claude/api", "", "off"},
		{"claude/api", "on", "on"},
		{"claude", "off", "off"},
		{"claude", "", "off"},
		{"claude/api", "", "on"},
		{"claude/api", "off", "off"},
	} {
		f, err := os.CreateTemp(dir, "stdout")
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"triage", tc.target}
		if tc.set != "" {
			args = append(args, tc.set)
		}
		stdout := os.Stdout
		os.Stdout = f
		runErr := session(ctx, args)
		os.Stdout = stdout
		f.Close()
		out, err := os.ReadFile(f.Name())
		if runErr != nil || err != nil || strings.TrimSpace(string(out)) != tc.target+": triage is "+tc.want {
			t.Fatalf("%v = %q, %v, %v; want %s", args, out, runErr, err, tc.want)
		}
	}
	a, err := st.GetAgent(ctx, "claude")
	if err != nil || a.Config["triage"] != "off" || a.Config["triage:api"] != "off" {
		t.Fatalf("stored settings: %v, %v", a.Config, err)
	}
}
