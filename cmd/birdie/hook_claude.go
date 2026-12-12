package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const claudePeerSendReason = `Send this through birdie instead, so it can be held and batched: use the birdie send_message tool with the session's address from list_agents, at priority p3, or p1 if it is an answer that was asked for, the final result of a task it gave you, or a new task or question it must act on. Only for a stop sign, or a decision that blocks you and only the recipient can make, send it again here with the message starting "p0:".`

// An empty result lets Claude Code continue without a hook decision.
func claudePreToolUse(stdin []byte) string {
	var ev struct {
		ToolName  string                     `json:"tool_name"`
		ToolInput map[string]json.RawMessage `json:"tool_input"`
	}
	if json.Unmarshal(stdin, &ev) != nil || ev.ToolName != "SendMessage" {
		return ""
	}
	to := stringField(ev.ToolInput, "to")
	if !strings.HasPrefix(to, "uds:") {
		return ""
	}
	// content is only a fallback for inputs that have no message at all.
	field := "message"
	if _, ok := ev.ToolInput[field]; !ok {
		field = "content"
	}
	text := stringField(ev.ToolInput, field)
	if strings.TrimSpace(text) == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), "p0:") {
		return ""
	}
	out, _ := json.Marshal(map[string]map[string]string{"hookSpecificOutput": {
		"hookEventName":            "PreToolUse",
		"permissionDecision":       "deny",
		"permissionDecisionReason": claudePeerSendReason,
	}})
	return string(out)
}

func stringField(fields map[string]json.RawMessage, key string) string {
	var value string
	if json.Unmarshal(fields[key], &value) != nil {
		return ""
	}
	return value
}

func claudeHook(args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 || args[0] != "pre-tool-use" {
		fmt.Fprintln(os.Stderr, "birdie hook: usage: birdie hook claude pre-tool-use")
		return nil
	}
	input, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err == nil {
		if decision := claudePreToolUse(input); decision != "" {
			fmt.Fprintln(out, decision)
		}
	}
	return nil
}
