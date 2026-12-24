package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// entryAt is a line of a made-up transcript, in the form Claude Code 2.1.358
// writes: ago is its age, and fields come after the common ones.
func entryAt(ago time.Duration, kind, fields string) string {
	return fmt.Sprintf(`{"parentUuid":"u0","isSidechain":false,"type":%q,"uuid":"u1","timestamp":%q,"sessionId":"desk"%s}`+"\n",
		kind, time.Now().Add(-ago).UTC().Format("2006-01-02T15:04:05.000Z"), fields)
}

func answerAt(ago time.Duration, stop string) string {
	return entryAt(ago, "assistant", `,"message":{"role":"assistant","content":[{"type":"text","text":"made up"}],"stop_reason":"`+stop+`"}`)
}

func promptAt(ago time.Duration) string {
	return entryAt(ago, "user", `,"message":{"role":"user","content":"made up"}`)
}

const bookkeeping = `{"type":"last-prompt","lastPrompt":"made up","sessionId":"desk"}` + "\n" + `{"type":"tools-used","tools":[],"sessionId":"desk"}` + "\n"

// queued is what Claude Code writes about its queue of waiting messages.
func queued(operations ...string) (lines string) {
	for _, o := range operations {
		lines += `{"type":"queue-operation","operation":"` + o + `","sessionId":"desk"}` + "\n"
	}
	return lines
}

// writeTranscript puts text where Claude Code keeps conversation desk's transcript.
func writeTranscript(t *testing.T, folder, text string) {
	t.Helper()
	dir := filepath.Join(claudeDir(), "projects", folder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "desk.jsonl"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestABusyClaudeWhoseTurnIsOverCountsAsIdle(t *testing.T) {
	started := promptAt(55 * time.Second)
	over := started + answerAt(40*time.Second, "end_turn")
	sidechain := strings.Replace(answerAt(40*time.Second, "end_turn"), `"isSidechain":false`, `"isSidechain":true`, 1)
	padding := strings.Repeat(entryAt(58*time.Second, "system", `,"content":"`+strings.Repeat("x", 1000)+`"`), 400)
	huge := `,"message":{"content":"` + strings.Repeat("x", transcriptTail) + `","stop_reason":"end_turn"}`
	for name, c := range map[string]struct {
		text string
		over bool
	}{
		"turn over":                       {over, true},
		"turn over in a long transcript":  {padding + over, true},
		"turn over, then notes on it":     {over + entryAt(40*time.Second, "attachment", `,"attachment":{"type":"hook_success"}`) + entryAt(37*time.Second, "system", `,"subtype":"turn_duration"`) + bookkeeping, true},
		"turn running":                    {over + promptAt(35*time.Second), false},
		"tool call pending":               {started + answerAt(40*time.Second, "tool_use"), false},
		"end_turn 26 seconds ago":         {started + answerAt(26*time.Second, "end_turn"), false},
		"end_turn in the future":          {started + answerAt(-time.Minute, "end_turn"), false},
		"turn interrupted":                {over + promptAt(38*time.Second) + entryAt(35*time.Second, "user", `,"message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}`), false},
		"turn ended by an API error":      {over + promptAt(38*time.Second) + entryAt(35*time.Second, "assistant", `,"isApiErrorMessage":true,"message":{"role":"assistant","content":[],"stop_reason":"stop_sequence"}`) + entryAt(35*time.Second, "system", `,"subtype":"turn_duration"`), false},
		"end_turn older than the status":  {answerAt(61*time.Second, "end_turn"), false},
		"message waiting for a Stop hook": {over + queued("enqueue"), false},
		"message taken back":              {over + queued("enqueue", "remove"), true},
		"two messages, both taken back":   {over + queued("enqueue", "enqueue", "remove", "remove"), true},
		"two messages, one taken back":    {over + queued("enqueue", "enqueue", "remove"), false},
		"message queued after a removal":  {over + queued("enqueue", "remove", "enqueue"), false},
		"message taken by a new turn":     {over + queued("enqueue", "dequeue"), false},
		"earlier message taken":           {over + queued("dequeue"), false},
		"one taken, one taken back":       {over + queued("enqueue", "enqueue", "dequeue", "remove"), false},
		"last line half written":          {over + strings.TrimSuffix(promptAt(35*time.Second), "\"}\n"), false},
		"last line without its newline":   {strings.TrimSuffix(over, "\n"), false},
		"last entry not JSON":             {over + "made up\n", false},
		"huge last entry":                 {started + entryAt(40*time.Second, "assistant", huge), false},
		"another conversation":            {strings.ReplaceAll(over, `"desk"`, `"old"`), false},
		"sidechain entry last":            {over + sidechain, false},
		"only a sidechain ended":          {started + sidechain, false},
		"unknown part of the chain":       {over + entryAt(35*time.Second, "something-new", ""), false},
		"no time":                         {started + strings.Replace(answerAt(40*time.Second, "end_turn"), `"timestamp"`, `"when"`, 1), false},
		"no conversation in it":           {bookkeeping, false},
		"empty":                           {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := claudeWithStatus(t, "busy")
			writeTranscript(t, "-made-up", c.text)
			f(c.over)
		})
	}
	t.Run("no file", func(t *testing.T) {
		claudeWithStatus(t, "busy")(false)
	})
	t.Run("no access", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root reads everything")
		}
		f := claudeWithStatus(t, "busy")
		writeTranscript(t, "-made-up", over)
		if err := os.Chmod(filepath.Join(claudeDir(), "projects", "-made-up", "desk.jsonl"), 0); err != nil {
			t.Fatal(err)
		}
		f(false)
	})
	t.Run("two files of that name", func(t *testing.T) {
		f := claudeWithStatus(t, "busy")
		writeTranscript(t, "-made-up", over)
		writeTranscript(t, "-moved", started)
		f(false)
	})
	t.Run("only in a linked folder", func(t *testing.T) {
		f := claudeWithStatus(t, "busy")
		writeTranscript(t, "../elsewhere", over)
		if err := os.MkdirAll(filepath.Join(claudeDir(), "projects"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(claudeDir(), "elsewhere"), filepath.Join(claudeDir(), "projects", "-linked")); err != nil {
			t.Skip(err)
		}
		f(false)
	})
	t.Run("the found file is remembered until it's gone", func(t *testing.T) {
		f := claudeWithStatus(t, "busy")
		f(false)
		writeTranscript(t, "-made-up", over)
		f(true)
		// Looking again would find two.
		writeTranscript(t, "-moved", started)
		f(true)
		if err := os.Remove(filepath.Join(claudeDir(), "projects", "-made-up", "desk.jsonl")); err != nil {
			t.Fatal(err)
		}
		f(false)
		writeTranscript(t, "-moved", over)
		f(true)
	})
	t.Run("waiting stays waiting", func(t *testing.T) {
		f := claudeWithStatus(t, "waiting")
		writeTranscript(t, "-made-up", over)
		f(false)
	})
}

// claudeWithStatus is a session desk whose registry has said status for a
// minute. The function it returns checks that every answer to "is a turn
// running" agrees.
func claudeWithStatus(t *testing.T, status string) func(over bool) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if err := os.Mkdir(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Minute)
	entry := fmt.Sprintf(`{"sessionId":"desk","status":%q,"statusUpdatedAt":%d}`, status, since.UnixMilli())
	if err := os.WriteFile(claudeSessionPath(4242), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &claudeHost{pid: 4242}
	h.once.Do(func() {})
	return func(over bool) {
		t.Helper()
		at, err := h.position()
		info := h.Session()
		wantAt, wantState := bus.Midturn, claudeStates[status]
		if over {
			wantAt, wantState = bus.Boundary, bus.StateIdle
		}
		if err != nil || at != wantAt || info.State != wantState || info.ID != "desk" {
			t.Fatalf("position = %q, %v, session = %+v, want %s and %s", at, err, info, wantAt, wantState)
		}
		if ago := time.Since(info.ActiveAt); over && (ago < 39*time.Second || ago > 59*time.Second) {
			t.Fatalf("active %s ago, want since the turn's end", ago)
		}
	}
}

// busyFor makes the registry say busy since d ago.
func (f *claudeInbox) busyFor(d time.Duration) {
	f.now.Add(-d.Milliseconds())
	f.status("busy")
	f.now.Add(d.Milliseconds())
}

func TestAP1ReachesAClaudeWhoseSubagentStillRuns(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	f.busyFor(time.Minute)
	writeTranscript(t, "-made-up", promptAt(55*time.Second)+answerAt(40*time.Second, "end_turn"))
	poll.resume <- nil
	poll = f.poll(t, "boundary")
	p1 := f.send(t, "alice", "p1", "answer")
	f.now.Add((3 * time.Second).Milliseconds())
	poll.resume <- nil
	f.frame(t, p1)
	f.poll(t, "boundary")
	f.statusIs(t, p1, bus.StatusDelivered)
}

func TestAP1WaitsForARunningTurnOfAClaudeWithASubagent(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	f.busyFor(time.Minute)
	over := promptAt(55*time.Second) + answerAt(40*time.Second, "end_turn")
	writeTranscript(t, "-made-up", over)
	poll.resume <- nil
	poll = f.poll(t, "boundary")
	p1 := f.send(t, "alice", "p1", "answer")
	unranked := f.send(t, "bob", "", "unranked")
	f.now.Add((3 * time.Second).Milliseconds())
	// A turn starts after the claim: the check just before writing sees it.
	poll.resume <- func() { writeTranscript(t, "-made-up", over+promptAt(0)) }
	f.frame(t, unranked)
	poll = f.poll(t, "midturn")
	f.statusIs(t, p1, bus.StatusQueued)
	poll.resume <- nil
	f.poll(t, "midturn")
	f.statusIs(t, p1, bus.StatusQueued)
}

func TestAnotherConversationsTranscriptIsLookedUpAnew(t *testing.T) {
	f := claudeWithStatus(t, "busy")
	writeTranscript(t, "-made-up", promptAt(55*time.Second)+answerAt(40*time.Second, "end_turn"))
	f(true)
	h := &claudeHost{transcriptOf: "old", transcript: filepath.Join(claudeDir(), "projects", "-made-up", "desk.jsonl")}
	if tail := h.transcriptEnd("new"); tail != nil {
		t.Fatalf("conversation new, which has no transcript, got %d bytes of another", len(tail))
	}
}

func TestAClaudeWaitingForItsSubagentGetsP3LikeAnIdleOne(t *testing.T) {
	for _, tc := range []struct {
		name        string
		quiet, wait time.Duration // before the p3 is sent, and after
		delivered   bool
	}{
		{"before the digest is due", 0, bus.DigestEvery - time.Second, false},
		{"when the digest is due", 0, bus.DigestEvery, true},
		{"new after 49 quiet minutes", bus.CacheIdle - time.Minute, 3 * time.Second, false},
		{"new after 50 quiet minutes", bus.CacheIdle, 3 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeInbox(t, "idle")
			poll := f.poll(t, "boundary")
			f.busyFor(time.Minute)
			writeTranscript(t, "-made-up", answerAt(40*time.Second, "end_turn"))
			f.now.Add(tc.quiet.Milliseconds())
			f.srv.syncSession(context.Background(), f.srv.host)
			p3 := f.send(t, "alice", "p3", "progress")
			f.now.Add(tc.wait.Milliseconds())
			poll.resume <- nil
			if tc.delivered {
				f.frame(t, p3)
			}
			f.poll(t, "boundary")
			want := bus.StatusQueued
			if tc.delivered {
				want = bus.StatusDelivered
			}
			f.statusIs(t, p3, want)
		})
	}
}
