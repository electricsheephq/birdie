package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestKindsCLIReadsAndSetsTheShadowSwitch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	t.Setenv("BIRDIE_DB", path)
	var out bytes.Buffer
	for _, tc := range []struct{ arg, want string }{
		{"", "shadow"}, {"off", "off"}, {"show", "off"}, {"shadow", "shadow"}, {"show", "shadow"},
	} {
		out.Reset()
		var args []string
		if tc.arg != "" {
			args = []string{tc.arg}
		}
		if err := kindsCmd(ctx, args, &out); err != nil || strings.TrimSpace(out.String()) != tc.want {
			t.Fatalf("kinds %q: %q, %v; want %q", tc.arg, &out, err, tc.want)
		}
	}
	if err := kindsCmd(ctx, []string{"enforce"}, &out); err == nil {
		t.Fatal("kinds accepted an unsupported mode")
	}
}

func TestThreadShowsKindAndStateBesideTheMessage(t *testing.T) {
	now := time.Now()
	msg := bus.Message{ID: "msg_1", ThreadID: "thr_1", From: "alice", To: "bob", Status: bus.StatusQueued,
		CreatedAt: now, Content: "update", Meta: map[string]string{"kind": "status", "state": "failing", "route": "digest"}}
	var out bytes.Buffer
	printThread(&out, nil, []store.Tracked{{Message: msg}}, true, now)
	if !strings.Contains(out.String(), "   Kind: status (failing)\n   update") || strings.Contains(out.String(), "digest") {
		t.Fatalf("thread output = %s", &out)
	}
}

func TestReportCountsExactlyTheRecordedWouldRoutesSourcesAndWarnings(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for i, row := range []struct{ from, route, source, warning string }{
		{"alice", "digest", "none", "missing"},
		{"alice", "digest", "prefix", ""},
		{"alice", "turn", "sender", "result_not_answer"},
		{"alice", "turn", "prefix", "result_not_answer"},
		{"alice", "now", "none", "missing"},
		{"alice", "stored", "sender", "ack_asks"},
		{"alice", "digest", "none", "invalid"},
		{"alice", "", "", ""},
		{"alice", "", "sender", "missing"},
		{"alice", "legacy-route", "sender", "legacy-warning"},
		{bus.SystemSender, "now", "sender", "missing"},
		{"bob", "turn", "sender", "missing"},
	} {
		m := bus.Message{ID: fmt.Sprintf("msg_%d", i), ThreadID: fmt.Sprintf("thr_%d", i), From: row.from,
			To: "bob", Status: bus.StatusQueued, Content: "update", CreatedAt: now.Add(-time.Hour),
			Meta: map[string]string{"route": row.route, "kind_source": row.source, "kind_warning": row.warning}}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := reportCmd(ctx, []string{"--db", path, "--to", "bob", "--json"}, &out, now); err != nil {
		t.Fatal(err)
	}
	var report store.InboxReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || len(report.Recipients) != 1 {
		t.Fatalf("report = %s, %v", &out, err)
	}
	for section, want := range map[string]map[string]int{
		"route":        {"digest": 3, "turn": 2, "now": 1, "stored": 1},
		"kind_source":  {"none": 3, "prefix": 2, "sender": 2},
		"kind_warning": {"missing": 2, "result_not_answer": 2, "ack_asks": 1, "invalid": 1},
	} {
		got := map[string]int{}
		for _, count := range report.Recipients[0].Sections[section] {
			got[count.Name] = count.Count
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s = %v, want %v", section, got, want)
		}
	}
	out.Reset()
	if err := reportCmd(ctx, []string{"--db", path, "--to", "bob"}, &out, now); err != nil {
		t.Fatal(err)
	}
	want := "- Would route:\n" +
		"  - By route: digest: 3. turn: 2. now: 1. stored: 1.\n" +
		"  - By kind source: none: 3. prefix: 2. sender: 2.\n" +
		"  - By kind warning: missing: 2. result_not_answer: 2. ack_asks: 1. invalid: 1.\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("Markdown counts differ from %q: %s", want, &out)
	}
}
