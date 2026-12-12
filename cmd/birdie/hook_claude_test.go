package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const claudePeerSendEvent = `{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"hello"}}`

func TestClaudeHookDeniesASendToAPeerSocket(t *testing.T) {
	for _, input := range []string{
		claudePeerSendEvent,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","content":"hello"}}`,
		// Only a leading "p0:" is a stop sign.
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"p0"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"p0 stop"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"p0 : stop"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"note p0: later"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"hello","content":"p0: stop"}}`,
	} {
		got := claudePreToolUse([]byte(input))
		var decision map[string]map[string]string
		if err := json.Unmarshal([]byte(got), &decision); err != nil {
			t.Fatalf("expected a JSON decision for %s, got %q: %v", input, got, err)
		}
		output := decision["hookSpecificOutput"]
		if len(decision) != 1 || len(output) != 3 || output["hookEventName"] != "PreToolUse" || output["permissionDecision"] != "deny" {
			t.Fatalf("expected exactly the three PreToolUse deny fields, got %s", got)
		}
		reason := output["permissionDecisionReason"]
		if !strings.Contains(reason, "send_message") || !strings.Contains(reason, "p3") {
			t.Fatalf("expected the reason to name send_message and p3, got %q", reason)
		}
	}
}

func TestClaudeHookLetsAP0StopSignThrough(t *testing.T) {
	for _, input := range []string{
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"p0: stop"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"  P0: stop","content":"hello"}}`,
	} {
		if got := claudePreToolUse([]byte(input)); got != "" {
			t.Errorf("expected silence for %s, got %q", input, got)
		}
	}
}

func TestClaudeHookSaysNothingForOtherRecipients(t *testing.T) {
	// A name can be a session, a subagent or a teammate, and the input doesn't say which.
	for _, to := range []string{"peer", "peer [a1b2c3]", "a1b2c3d4", "local_x"} {
		input := strings.Replace(claudePeerSendEvent, "uds:x", to, 1)
		if got := claudePreToolUse([]byte(input)); got != "" {
			t.Errorf("expected silence for %q, got %q", to, got)
		}
	}
}

func TestClaudeHookSaysNothingForOtherTools(t *testing.T) {
	input := strings.Replace(claudePeerSendEvent, "SendMessage", "Bash", 1)
	if got := claudePreToolUse([]byte(input)); got != "" {
		t.Fatalf("expected silence for Bash, got %q", got)
	}
}

func TestClaudeHookAllowsWhatItCannotRead(t *testing.T) {
	for _, input := range []string{
		"",
		"garbage",
		`{"tool_name":"SendMessage","tool_input":"unexpected"}`,
		`{"tool_name":"SendMessage","tool_input":{"to":42,"message":"hello"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":{"text":"hello"}}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x"}}`,
		`{"tool_name":"SendMessage","tool_input":null}`,
		`{"tool_name":"SendMessage","tool_input":{"to":null,"message":"hello"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"  \n "}}`,
		// A message field that isn't text isn't replaced by content.
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":"","content":"hello"}}`,
		`{"tool_name":"SendMessage","tool_input":{"to":"uds:x","message":{"text":"hello"},"content":"hello"}}`,
	} {
		if got := claudePreToolUse([]byte(input)); got != "" {
			t.Errorf("expected silence for %q, got %q", input, got)
		}
	}
}

func TestClaudeHookNeedsNoAgentNameOrToken(t *testing.T) {
	stdout, stderr := runClaudeHook(t, "pre-tool-use")
	if strings.Contains(stderr, "--as") {
		t.Fatalf("Claude hook asked for an agent name: %q", stderr)
	}
	if stderr != "" || strings.TrimSpace(stdout) != claudePreToolUse([]byte(claudePeerSendEvent)) {
		t.Fatalf("expected only the peer-send decision, got stdout %q and stderr %q", stdout, stderr)
	}
}

func TestClaudeHookSaysNothingForAnUnknownEvent(t *testing.T) {
	stdout, stderr := runClaudeHook(t, "stop")
	if stdout != "" || !strings.Contains(stderr, "usage: birdie hook claude pre-tool-use") {
		t.Fatalf("expected only usage on stderr, got stdout %q and stderr %q", stdout, stderr)
	}
}

func runClaudeHook(t *testing.T, event string) (stdout, stderr string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BIRDIE_TOKEN", "")
	t.Setenv("BIRDIE_NAME", "")
	if err := os.Unsetenv("BIRDIE_NAME"); err != nil {
		t.Fatal(err)
	}
	stream := func() *os.File {
		f, err := os.CreateTemp(home, "stream-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	in, out, errOut := stream(), stream(), stream()
	if _, err := in.WriteAt([]byte(claudePeerSendEvent), 0); err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, out, errOut
	defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()
	if err := hook(context.Background(), []string{"claude", event}); err != nil {
		t.Fatal(err)
	}
	read := func(f *os.File) string {
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return read(out), read(errOut)
}

func TestClaudeHookIsSilentForOtherArgumentsAndOversizedInput(t *testing.T) {
	for _, args := range [][]string{nil, {"pre-tool-use", "extra"}} {
		var out bytes.Buffer
		if err := claudeHook(args, strings.NewReader(claudePeerSendEvent), &out); err != nil || out.Len() != 0 {
			t.Errorf("args %q: expected silence, got %q, %v", args, out.String(), err)
		}
	}
	// Past 1 MiB the event is cut off, can't be read, and is allowed.
	big := strings.Replace(claudePeerSendEvent, "hello", strings.Repeat("x", 1<<20), 1)
	var out bytes.Buffer
	if err := claudeHook([]string{"pre-tool-use"}, strings.NewReader(big), &out); err != nil || out.Len() != 0 {
		t.Fatalf("expected silence for an oversized event, got %d bytes, %v", out.Len(), err)
	}
}
