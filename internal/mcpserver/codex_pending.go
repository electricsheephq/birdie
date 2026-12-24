package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Reading Birdie doesn't remove a reminder from the Codex input queue.
// Check only when we would otherwise append one. Never delete a queued
// input: the user can edit it between a list and an unconditional delete.
// Unsupported clients, large replies and errors keep the normal wakeup.
func (h *codexHost) noticeQueued(ctx context.Context, session string) bool {
	if session == "" || h.current() != session {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--stdio")
	cmd.Dir = h.fallback.Cwd
	// This process only needs Codex's environment, never a Birdie credential.
	env := cmd.Environ()
	cmd.Env = env[:0]
	for _, entry := range env {
		if !strings.HasPrefix(entry, "BIRDIE_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return false
	}

	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return false
	}

	if err = cmd.Start(); err != nil {
		return false
	}
	defer func() {
		in.Close()
		out.Close()
		_ = cmd.Wait()
	}()

	// Only the thread ID leaves the bridge. Don't log queue contents or
	// propagate them to either Birdie server.
	lines := bufio.NewScanner(io.LimitReader(out, 2<<20))
	lines.Buffer(nil, 2<<20)
	enc := json.NewEncoder(in)
	rpc := func(id int, method string, params any, result any) bool {
		if enc.Encode(map[string]any{"id": id, "method": method, "params": params}) != nil {
			return false
		}
		for lines.Scan() {
			var response struct {
				ID     int
				Result json.RawMessage
			}
			if json.Unmarshal(lines.Bytes(), &response) != nil {
				return false
			}
			if response.ID == id {
				return len(response.Result) > 0 && json.Unmarshal(response.Result, result) == nil
			}
		}
		return false
	}
	init := map[string]any{
		"clientInfo":   map[string]string{"name": "birdie", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}
	if !rpc(1, "initialize", init, &struct{}{}) || enc.Encode(map[string]string{"method": "initialized"}) != nil {
		return false
	}
	params := map[string]any{"threadId": session, "limit": 100}
	const maxPages = 10
	for pageNo := 0; pageNo < maxPages; pageNo++ {
		var page struct {
			Data []struct {
				Input []struct {
					Type, Text string
					Elements   []json.RawMessage `json:"text_elements"`
				}
			}
			NextCursor string
		}
		if !rpc(2+pageNo, "thread/queue/list", params, &page) {
			return false
		}
		for _, item := range page.Data {
			if len(item.Input) != 1 {
				continue
			}
			part := item.Input[0]
			if part.Type == "text" && len(part.Elements) == 0 && part.Text == h.notice() {
				return true
			}
		}
		if page.NextCursor == "" {
			return false
		}
		params["cursor"] = page.NextCursor
	}
	return false
}
