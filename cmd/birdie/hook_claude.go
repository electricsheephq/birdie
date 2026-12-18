package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const claudePeerSendReason = `Send this through birdie instead, so it can be held and batched: use birdie's send_message tool with the session's address from birdie's list_agents. Use priority p3 by default, also for results that need nothing from the recipient, even the final result of a task it gave you; p1 only if your message is an answer or result the recipient is waiting on (it asked a question, or said it is holding for it), a result it must act on (a choice, an approval, a fix), or a new task or question the recipient must act on; p0 if it is a decision that blocks you and only the recipient can make. For a stop sign only, send it again here with the message starting "p0:".`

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
