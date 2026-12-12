package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestReportCLIFiltersAndWritesBothFormatsWithoutLeakingContent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const content = "SECRET-CONTENT-7f3a"
	const meta = "SECRET-META-9b1c"
	now := time.Date(2026, 11, 30, 4, 5, 6, 0, time.UTC)
	if err := st.UpsertSession(ctx, bus.Session{Agent: "alice", ID: "work", Name: "Eva's run", ActiveAt: now, LastSeen: now}); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"bob", "carol"} {
		m := bus.Message{ID: "msg_" + to, ThreadID: "thr_" + to, From: "alice", To: to, Status: bus.StatusQueued,
			FromSession: "work", CreatedAt: now.Add(-7 * 24 * time.Hour), Content: content, Meta: map[string]string{"other": meta}}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BIRDIE_DB", path)
	var stdout bytes.Buffer
	if err := reportCmd(ctx, []string{"--to", "bob"}, &stdout, now); err != nil {
		t.Fatal(err)
	}
	markdown := stdout.String()
	for _, want := range []string{"2026-11-23T04:05:06Z to 2026-11-30T04:05:06Z", "## bob",
		"Total counted: 1", "unranked 1 (100%)", "new_thread: 1 (0 replied)", "Eva's run: 1",
		"unranked: 0 released, 0 held, none delivered.", "No action by kind:"} {
		if !strings.Contains(markdown, want) {
			t.Errorf("Markdown missing %q", want)
		}
	}
	if strings.Contains(markdown, "## carol") {
		t.Error("Markdown included an unselected recipient")
	}

	out := filepath.Join(t.TempDir(), "report.json")
	args := []string{"--db", path, "--to", "carol", "--since", "2026-11-23",
		"--until", "2026-12-01T00:00:00+07:00", "--json", "--out", out}
	stdout.Reset()
	if err := reportCmd(ctx, args, &stdout, now); err != nil {
		t.Fatal(err)
	}
	if stdout.Len() != 0 {
		t.Error("--out also wrote to stdout")
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("output mode = %o, want 644", info.Mode().Perm())
	}
	var report store.InboxReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Recipients) != 1 || report.Recipients[0].Recipient != "carol" || report.Recipients[0].Total != 1 {
		t.Fatalf("wrong JSON recipient or count: %+v", report.Recipients)
	}
	if report.Since.Format(time.RFC3339) != "2026-11-23T00:00:00Z" || report.Until.Format(time.RFC3339) != "2026-11-30T17:00:00Z" {
		t.Errorf("wrong explicit window: %s to %s", report.Since, report.Until)
	}
	if want := `"holding":{"released":0,"held":0,"delivered":0,"avg_minutes":null,"max_minutes":null}`; !bytes.Contains(data, []byte(want)) {
		t.Error("JSON omitted the zero delivery count or null holding times")
	}
	for _, output := range []string{markdown, string(data)} {
		for _, secret := range []string{content, meta, path} {
			if strings.Contains(output, secret) {
				t.Error("output included a content sentinel, unrequested metadata, or the DB path")
			}
		}
	}

	if err := reportCmd(ctx, []string{"--db", path, "--out", out}, &stdout, now); err != nil {
		t.Fatal(err)
	}
	overwritten, err := os.ReadFile(out)
	if err != nil || !bytes.HasPrefix(overwritten, []byte("# Inbox report\n")) {
		t.Fatalf("--out did not overwrite the file with Markdown: %v", err)
	}
	if err := reportCmd(ctx, []string{"--db", path, "--out", path}, &stdout, now); err == nil {
		t.Fatal("--out accepted the input database path")
	}
}

func TestReportNoActionUsesTheRunTimeAndIncludesTheExactDeadline(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	for _, d := range []struct {
		id  string
		age time.Duration
	}{
		{"pending", time.Hour}, {"eligible", 24 * time.Hour},
		{"acted", 24 * time.Hour}, {"replied", 25 * time.Hour},
	} {
		m := bus.Message{ID: "msg_" + d.id, ThreadID: "thr_" + d.id, From: "alice", To: "bob",
			Status: bus.StatusQueued, CreatedAt: now.Add(-d.age - time.Minute)}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkDelivered(ctx, m.ID, now.Add(-d.age)); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := st.MarkReplied(ctx, "msg_replied", "bob", "", false); !ok || err != nil {
		t.Fatalf("fixture was not marked replied: %v", err)
	}
	if err := st.InsertMessage(ctx, bus.Message{ID: "msg_action", ThreadID: "thr_acted", From: "bob", To: "alice",
		Status: bus.StatusQueued, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	args := []string{"--db", path, "--to", "bob", "--until", now.Add(-30 * time.Minute).Format(time.RFC3339)}
	var stdout bytes.Buffer
	if err := reportCmd(ctx, args, &stdout, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"No action by sender: alice: 1 of 3 eligible (33%), 1 within 24 h.",
		"No action by kind: none: 1 of 3 eligible (33%), 1 within 24 h.",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("Markdown missing %q", want)
		}
	}
	stdout.Reset()
	if err := reportCmd(ctx, append(args, "--json"), &stdout, now); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"alice", "none"} {
		if want := `{"name":"` + label + `","count":1,"eligible":3,"share":0.3333,"pending":1}`; !strings.Contains(stdout.String(), want) {
			t.Errorf("JSON missing %s", want)
		}
	}
}

func TestReportCLIRejectsReversedOrEmptyWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	for _, since := range []string{"2026-12-01", "2026-11-30"} {
		t.Run(since, func(t *testing.T) {
			args := []string{"--db", path, "--since", since, "--until", "2026-11-30"}
			var stdout bytes.Buffer
			err := reportCmd(context.Background(), args, &stdout, time.Now())
			if err == nil || !strings.Contains(err.Error(), "usage: --since must be before --until") {
				t.Fatalf("expected window usage error, got %v", err)
			}
		})
	}
}

func TestReportCLIRejectsOutputInTheResolvedDatabaseDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	links := t.TempDir()
	dbLink := filepath.Join(links, "linked.db")
	outputDirLink := filepath.Join(links, "data")
	if err := os.Symlink(path, dbLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, outputDirLink); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, tt := range []struct{ name, db, out string }{
		{"symlinked database", dbLink, filepath.Join(dir, "symlink.md")},
		{"symlinked output directory", path, filepath.Join(outputDirLink, "directory.md")},
		{"relative output", path, "relative.md"},
		{"absolute output", "bus.db", filepath.Join(dir, "absolute.md")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := reportCmd(context.Background(), []string{"--db", tt.db, "--out", tt.out}, &stdout, time.Now())
			if err == nil || !strings.Contains(err.Error(), "--out must be outside the database directory") {
				t.Errorf("expected database directory error, got %v", err)
			}
			if _, err := os.Stat(tt.out); !os.IsNotExist(err) {
				t.Errorf("expected no output file, stat error = %v", err)
			}
		})
	}
}

func TestReportCLIRejectsBadDatesAndDoesNotCreateMissingDatabases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	now := time.Now()
	var stdout bytes.Buffer
	err := reportCmd(context.Background(), []string{"--db", path, "--since", "yesterday"}, &stdout, now)
	if err == nil || !strings.Contains(err.Error(), "--since must be RFC3339 or YYYY-MM-DD") {
		t.Fatalf("expected --since usage error, got %v", err)
	}
	if err := reportCmd(context.Background(), []string{"--db", path}, &stdout, now); err == nil {
		t.Fatal("missing database succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing database was created: %v", err)
	}
	if stdout.Len() != 0 {
		t.Error("failed report emitted output")
	}
}

func TestReportCLIIsDispatchedByMain(t *testing.T) {
	const childDB = "BIRDIE_REPORT_TEST_CHILD_DB"
	if path := os.Getenv(childDB); path != "" {
		os.Args = []string{"birdie", "report", "--db", path, "--json"}
		main()
		os.Exit(0)
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	path := filepath.Join(dir, "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReportCLIIsDispatchedByMain$")
	cmd.Env = append(os.Environ(), childDB+"="+path)
	got, err := cmd.Output()
	if err != nil || !json.Valid(got) {
		t.Fatalf("report main dispatch failed: %v, %q", err, got)
	}
}

func TestReportMarkdownShowsSenderPrioritiesAndMailBetweenSessions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 30, 4, 5, 6, 0, time.UTC)
	for id, name := range map[string]string{"a": "pm", "b": "maint"} {
		if err := st.UpsertSession(ctx, bus.Session{Agent: "claude", ID: id, Name: name, ActiveAt: now, LastSeen: now}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []bus.Message{
		{ID: "msg_peer", From: "claude", FromSession: "a", ToSession: "b", Priority: "p1"},
		{ID: "msg_eva", From: "eva", ToSession: "b", Priority: "p3"},
	} {
		m.ThreadID, m.To, m.Status, m.CreatedAt, m.Content = "thr_"+m.ID, "claude", bus.StatusQueued, now.Add(-time.Hour), "x"
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.MarkDelivered(ctx, "msg_eva", now.Add(-50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := reportCmd(ctx, []string{"--db", path, "--to", "claude"}, &stdout, now); err != nil {
		t.Fatal(err)
	}
	markdown := stdout.String()
	for _, want := range []string{
		"- Excluded self-addressed: 1 (1 between two of its sessions; see Between sessions)\n",
		"  - eva: 1 (p3 1), in 1 deliveries (1 alone)\n",
		"- Between sessions (",
		"  - From:\n    - pm: 1 (p1 1), in 0 deliveries (0 alone)\n  - To: maint 1.\n- Shape:",
	} {
		if !strings.Contains(markdown, want) {
			t.Errorf("Markdown missing %q in:\n%s", want, markdown)
		}
	}
}
