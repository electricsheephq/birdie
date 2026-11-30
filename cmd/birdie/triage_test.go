package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		args := []string{"triage", tc.target}
		if tc.set != "" {
			args = append(args, tc.set)
		}
		want := tc.target + ": triage is " + tc.want
		if tc.target == "claude/api" {
			want += "\nno session has this name yet"
		}
		if out, err := runTriageSession(t, args...); err != nil || out != want {
			t.Fatalf("%v = %q, %v; want %q", args, out, err, want)
		}
	}
	a, err := st.GetAgent(ctx, "claude")
	if err != nil || a.Config["triage"] != "off" || a.Config["triage:api"] != "off" {
		t.Fatalf("stored settings: %v, %v", a.Config, err)
	}
}

func TestSessionTriageResolvesNamedSessionsAndInheritsTheAgentSetting(t *testing.T) {
	for _, target := range []string{"claude/api", "claude/api#a1b2", "claude/a1b2"} {
		t.Run(target, func(t *testing.T) {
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
			b := bus.New(st, nil)
			now := time.Now()
			b.Now = func() time.Time { return now }
			if err := b.ReportSession(ctx, "claude", "a1b2", bus.SessionInput{Name: "api", Tier: bus.TierPush}); err != nil {
				t.Fatal(err)
			}
			set := func(addr, value, want string) {
				t.Helper()
				out, err := runTriageSession(t, "triage", addr, value)
				if err != nil {
					t.Errorf("triage %s %s: %v", addr, value, err)
				} else if out != want {
					t.Errorf("triage %s %s = %q, want %q", addr, value, out, want)
				}
			}
			claim := func(batch int, want int) {
				t.Helper()
				for i, priority := range []string{"p1", "p3", "p3"} {
					if err := st.InsertMessage(ctx, bus.Message{
						ID: fmt.Sprintf("%d-%d", batch, i), ThreadID: "thread", From: "alice", To: "claude", ToSession: "a1b2",
						Content: "update", Priority: priority, Status: bus.StatusQueued, CreatedAt: now,
						Meta: map[string]string{"kind": "status", "state": "running"},
					}); err != nil {
						t.Fatal(err)
					}
				}
				now = now.Add(bus.Coalesce)
				msgs, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "claude", Session: "a1b2", At: bus.Boundary, Push: true, Triage: true})
				if err != nil || len(msgs) != want {
					t.Errorf("claim %d got %d messages, %v; want %d", batch, len(msgs), err, want)
				}
			}

			set("claude", "on", "claude: triage is on")
			claim(1, 2)
			covers := "\ncovers: claude/api#a1b2 (running)"
			set(target, "off", "claude/api: triage is off"+covers)
			claim(2, 3)
			set(target, "inherit", "claude/api: triage is on"+covers)
			claim(3, 2)
			a, err := st.GetAgent(ctx, "claude")
			if _, found := a.Config["triage:api"]; err != nil || found || len(a.Config) != 1 {
				t.Fatalf("inherit left a per-session setting: %v, %v", a.Config, err)
			}
			if _, err := runTriageSession(t, "triage", "claude", "inherit"); err == nil {
				t.Error("inherit requires a session name")
			}
		})
	}
}

func TestSessionSettingNamesTheCommandForAnUnnamedSession(t *testing.T) {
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
	if err := bus.New(st, nil).ReportSession(ctx, "claude", "a1b2", bus.SessionInput{Tier: bus.TierPush}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command, value, setting string
	}{
		{"triage", "on", "triage"},
		{"unranked", "p1", "unranked mail"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			_, err := runTriageSession(t, tc.command, "claude/a1b2", tc.value)
			want := "session claude/a1b2 has no name; set " + tc.setting + " for claude instead"
			if err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}

func TestSessionUsageIncludesTriage(t *testing.T) {
	t.Setenv("BIRDIE_DB", filepath.Join(t.TempDir(), "bus.db"))
	if err := session(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "triage AGENT[/NAME] [on|off|inherit]") {
		t.Fatalf("session usage = %v", err)
	}
}

func runTriageSession(t *testing.T, args ...string) (string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stdout := os.Stdout
	os.Stdout = f
	runErr := session(context.Background(), args)
	os.Stdout = stdout
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out)), runErr
}
