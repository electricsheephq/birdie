package mcpserver

import (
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
	started := promptAt(50 * time.Second)
	over := started + answerAt(20*time.Second, "end_turn")
	sidechain := strings.Replace(answerAt(20*time.Second, "end_turn"), `"isSidechain":false`, `"isSidechain":true`, 1)
	padding := strings.Repeat(entryAt(55*time.Second, "system", `,"content":"`+strings.Repeat("x", 1000)+`"`), 400)
	huge := `,"message":{"content":"` + strings.Repeat("x", transcriptTail) + `","stop_reason":"end_turn"}`
	for name, c := range map[string]struct {
		text string
		over bool
	}{
		"turn over":                       {over, true},
		"turn over in a long transcript":  {padding + over, true},
		"turn over, then notes on it":     {over + entryAt(20*time.Second, "attachment", `,"attachment":{"type":"hook_success"}`) + entryAt(17*time.Second, "system", `,"subtype":"turn_duration"`) + bookkeeping, true},
		"turn running":                    {over + promptAt(16*time.Second), false},
		"tool call pending":               {started + answerAt(20*time.Second, "tool_use"), false},
		"end_turn 12 seconds ago":         {started + answerAt(12*time.Second, "end_turn"), false},
		"end_turn followed after 12 s":    {started + answerAt(40*time.Second, "end_turn") + answerAt(28*time.Second, "tool_use"), false},
		"end_turn older than the status":  {answerAt(61*time.Second, "end_turn"), false},
		"message waiting for a Stop hook": {over + `{"type":"queue-operation","operation":"enqueue","sessionId":"desk"}` + "\n", false},
		"last line half written":          {over + strings.TrimSuffix(promptAt(16*time.Second), "\"}\n"), false},
		"last line without its newline":   {strings.TrimSuffix(over, "\n"), false},
		"last entry not JSON":             {over + "made up\n", false},
		"huge last entry":                 {started + entryAt(20*time.Second, "assistant", huge), false},
		"another conversation":            {strings.ReplaceAll(over, `"desk"`, `"old"`), false},
		"sidechain entry last":            {over + sidechain, false},
		"only a sidechain ended":          {started + sidechain, false},
		"unknown part of the chain":       {over + entryAt(16*time.Second, "something-new", ""), false},
		"no time":                         {started + strings.Replace(answerAt(20*time.Second, "end_turn"), `"timestamp"`, `"when"`, 1), false},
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
		if ago := time.Since(info.ActiveAt); over && (ago < 19*time.Second || ago > 40*time.Second) {
			t.Fatalf("active %s ago, want since the turn's end", ago)
		}
	}
}

// busyFor makes the registry say busy since a minute ago.
func (f *claudeInbox) busyFor(d time.Duration) {
	f.now.Add(-d.Milliseconds())
	f.status("busy")
	f.now.Add(d.Milliseconds())
}

func TestAP1ReachesAClaudeWhoseSubagentStillRuns(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	f.busyFor(time.Minute)
	writeTranscript(t, "-made-up", promptAt(50*time.Second)+answerAt(20*time.Second, "end_turn"))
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
	over := promptAt(50*time.Second) + answerAt(20*time.Second, "end_turn")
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
