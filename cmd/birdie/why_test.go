package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestServeBackfillsDecisionMemosOnStartup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	path := filepath.Join(dir, "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := bus.Message{ID: "old_ask", ThreadID: "old_thread", From: "al", To: "eva",
		Content: "DECISION: Keep the canary?\nPROBLEM: wavemarker", Meta: map[string]string{"kind": "decision"},
		Status: bus.StatusDelivered, CreatedAt: time.Now().Add(-time.Hour)}
	err = st.InsertMessage(t.Context(), old)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, []string{"--addr", "127.0.0.1:0", "--db", path}) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		matches, err := store.SearchDecisions(ctx, path, []string{"wavemarker"}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 1 && matches[0].MessageID == old.ID {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("startup did not index the old ask")
		case <-tick.C:
		}
	}
}

func TestWhyFindsMemoAndTargetTermsOnAReadOnlyDatabase(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	path := filepath.Join(dir, "decision #log?.db")
	// Store.Open's writer DSN takes a plain path. Rename after writing to
	// also exercise URI escaping on the read path.
	initial := filepath.Join(dir, "bus.db")
	st, err := store.Open(initial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for i := range 6 {
		content := "PROBLEM: ballast"
		if i == 0 {
			content += " ballast ballast ballast because of glassfinch"
		}
		m := bus.Message{
			ID: fmt.Sprintf("msg_%d", i), ThreadID: fmt.Sprintf("thr_%d", i),
			From: "al", To: "eva", Content: content, CreatedAt: time.Date(2026, 12, 15, 8, i, 0, 0, time.UTC),
		}
		d := bus.DecisionAsk{
			DecisionMessage: bus.DecisionMessage{Message: m, Seq: int64(i + 1)},
			Ask:             "Try the pin?\nReply: yes | no",
			Target:          fmt.Sprintf("repo/#%d (pin)", 392+i),
			Form:            "ok",
		}
		if err := st.InsertDecision(t.Context(), d); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(initial, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"glassfinch", `repo/#392: ("pin")+?`} {
		var out bytes.Buffer
		if err := whyCmd(t.Context(), []string{query, "--db", path, "--json"}, &out); err != nil {
			t.Fatalf("why %q: %v", query, err)
		}
		var got whyResults
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := store.DecisionMatch{Date: "2026-12-15", Verdict: "no answer", Target: "repo/#392 (pin)",
			Sender: "al", Recipient: "eva", MessageID: "msg_0", Ask: "Try the pin? Reply: yes | no"}
		// Any term may match, so other pins come back too; the full match ranks first.
		if len(got.Decisions) == 0 || got.Decisions[0] != want || len(got.ADRs) != 0 {
			t.Fatalf("why %q: %+v", query, got)
		}
	}

	for _, tc := range []struct {
		flags []string
		count int
	}{{nil, 5}, {[]string{"--limit", "1"}, 1}} {
		var out bytes.Buffer
		if err := whyCmd(t.Context(), append([]string{"ballast", "--db", path}, tc.flags...), &out); err != nil {
			t.Fatal(err)
		}
		result := strings.TrimSpace(out.String())
		if strings.Count(result, "\n")+1 != tc.count ||
			!strings.HasPrefix(result, "2026-12-15  no answer  repo/#392 (pin)  al -> eva  msg_0  Try the pin? Reply: yes | no") {
			t.Fatalf("ranked results: %s", result)
		}
	}
	for _, query := range []string{"absent", `#@?$"'()`} {
		var out bytes.Buffer
		if err := whyCmd(t.Context(), []string{query, "--db", path}, &out); err != nil || out.String() != "No matching decisions or ADRs.\n" {
			t.Fatalf("empty search: %q, %v", out.String(), err)
		}
	}
}

func TestWhyRanksADRFilesFromRepeatableRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	repoA := filepath.Join(home, "repos", "one")
	repoB := filepath.Join(home, "other repos", "two")
	var paths []string
	for i, repo := range []string{repoA, repoB, repoA, repoB} {
		dir := filepath.Join(repo, "docs", "adr")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, fmt.Sprintf("00%d.md", i))
		text := fmt.Sprintf("# Choice %d\n\n%s\n", i, strings.Repeat("quartz ", i+1))
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, file)
	}
	var out bytes.Buffer
	if err := whyCmd(t.Context(), []string{"quartz", "--db", path, "--json",
		"--adr-root", "~/other repos/*", "--adr-root", "~/repos/*", "--adr-root", repoA}, &out); err != nil {
		t.Fatal(err)
	}
	var got whyResults
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Decisions) != 0 || len(got.ADRs) != 3 {
		t.Fatalf("wanted only the top 3 ADRs: %+v", got)
	}
	for i, adr := range got.ADRs {
		if adr.Path != paths[3-i] || adr.Title != fmt.Sprintf("Choice %d", 3-i) {
			t.Fatalf("wrong ADR rank %d: %+v", i, adr)
		}
	}
	out.Reset()
	if err := whyCmd(t.Context(), []string{"quartz", "--db", path}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), paths[2]+"  Choice 2") ||
		!strings.Contains(out.String(), paths[0]+"  Choice 0") || strings.Contains(out.String(), paths[3]) {
		t.Fatalf("default ADR roots: %s", out.String())
	}
}

func TestWhyDoesNotCreateAMissingDatabase(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	path := filepath.Join(dir, "missing.db")
	var out bytes.Buffer
	if err := whyCmd(t.Context(), []string{"quartz", "--db", path}, &out); err == nil {
		t.Fatal("searching a missing database returned no error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("search created a database: %v", err)
	}
}

func TestWhyOpensWithoutRunningMigrations(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	path := filepath.Join(dir, "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TABLE agents"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := whyCmd(t.Context(), []string{"quartz", "--db", path}, &out); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := raw.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='agents')").Scan(&exists); err != nil || exists {
		t.Fatalf("search migrated the database: %v, %v", exists, err)
	}
}
