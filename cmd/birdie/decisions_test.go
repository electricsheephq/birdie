package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestDecisionsCommandsChangeAndShowStoredRules(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bus.db")
	now := time.Now()
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := decisionsCmd(ctx, append(args, "--db", path), &out, now); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := run("mode"); got != "warn\n" {
		t.Fatalf("default mode: %q", got)
	}
	if got := run("mode", "enforce"); got != "enforce\n" {
		t.Fatalf("set mode: %q", got)
	}
	run("config", "set", "owners", "eva,alex")
	run("config", "set", "required", `["target","evidence"]`)
	run("config", "set", "lint_block_chars", "off")
	run("config", "set", "block_chars", "1800")
	run("config", "set", "one_way_needs_holding", "false")
	raw := run("config", "show")
	var got bus.DecisionFormConfig
	if err := json.Unmarshal([]byte(raw), &got); err != nil ||
		got.Mode != "enforce" || got.BlockChars != 1800 || got.LintBlockChars || got.OneWayNeedsHolding ||
		strings.Join(got.Owners, ",") != "eva,alex" || strings.Join(got.Required, ",") != "TARGET,EVIDENCE" {
		t.Fatalf("config: %s (%v)", raw, err)
	}
	for _, args := range [][]string{
		{"mode", "bad"}, {"config", "set", "block_chars", "0"}, {"config", "set", "unknown", "true"},
	} {
		if err := decisionsCmd(ctx, append(args, "--db", path), &bytes.Buffer{}, now); err == nil {
			t.Fatalf("invalid command succeeded: %v", args)
		}
	}
	if unchanged := run("config"); unchanged != raw {
		t.Fatalf("invalid command changed config: %s", unchanged)
	}
}

func TestDecisionsReportCountsOnlyStoredDecisionsToCurrentOwners(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bus sample.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetState(ctx, bus.DecisionFormKey, `{"owners":["eva","alex"]}`); err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := today.Add(12 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	for _, row := range []struct {
		id, to, kind, form, missing string
		at                          time.Time
	}{
		{"a", "eva", "decision", "ok", "", today},
		{"b", "alex", "decision", "lint", "", today},
		{"c", "eva", "decision", "incomplete", "TARGET,UNDO,TARGET,one_way_proceed_at", today},
		{"d", "eva", "decision", "", "", today},
		{"e", "eva", "decision", "incomplete", "TARGET", today},
		{"f", "eva", "fyi", "lint", "", today},
		{"g", "bob", "decision", "ok", "", today},
		{"h", "eva", "decision", "ok", "", yesterday},
		{"i", "eva", "decision", "ok", "", yesterday.Add(-time.Millisecond)},
		{"j", "eva", "decision", "ok", "", now.Add(time.Millisecond)},
	} {
		m := bus.Message{ID: row.id, ThreadID: row.id, From: "alice", To: row.to, CreatedAt: row.at,
			Content: "private memo body", Meta: map[string]string{"kind": row.kind, "form": row.form, "form_missing": row.missing}}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// A DECISION: line the bus read as the kind is not the sender's decision, so it isn't counted.
	inferred := bus.Message{ID: "k", ThreadID: "k", From: "alice", To: "eva", CreatedAt: today, Content: "DECISION: yes",
		Meta: map[string]string{"kind": "decision", "kind_source": "prefix", "form": "lint", "form_lint": "wrong_kind"}}
	if err := st.InsertMessage(ctx, inferred); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := decisionsCmd(ctx, []string{"report", "--days", "2", "--db", path}, &out, now); err != nil {
		t.Fatal(err)
	}
	const want = `Decisions to owners, 2026-12-14 through 2026-12-15 (UTC)
2026-12-14  total 1  ok 1 (100.0%)  lint 0 (0.0%)  incomplete 0 (0.0%)  unchecked 0 (0.0%)
2026-12-15  total 5  ok 1 (20.0%)  lint 1 (20.0%)  incomplete 2 (40.0%)  unchecked 1 (20.0%)
  most missing: TARGET (2), UNDO (1)
`
	if got := out.String(); got != want {
		t.Fatalf("report:\n%s\nwant:\n%s", got, want)
	}
}
