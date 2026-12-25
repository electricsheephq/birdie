package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Reading Birdie doesn't remove a reminder from the Codex input queue.
// Check only when we would otherwise append one. Never delete a queued
// input: the user can edit it between a list and an unconditional delete.
// Unsupported clients, large replies and errors keep the normal wakeup.
// header is that of a message to look for as well, or empty.
func (s *Server) inspectQueue(ctx context.Context, h *codexHost, session string, pair *codexPair, checkTurn bool, header string) codexSnapshot {
	snap := h.inspectQueue(ctx, session, pair, checkTurn, header)
	if snap.fail == "" {
		h.checkFails = nil
	} else if ctx.Err() == nil && !slices.Contains(h.checkFails, snap.fail) {
		h.checkFails = append(h.checkFails, snap.fail)
		s.log.Printf("Codex queue check: %s", snap.fail)
	}
	return snap
}

type codexTurn struct {
	ID, Status  string
	StartedAt   int64
	CompletedAt *int64
}
type codexSnapshot struct {
	own, peer, joint bool
	turn             codexTurn
	timeout          bool
	found            bool   // header is in the queue, or a turn started with it
	fail             string // why the queue couldn't be read
}

func (h *codexHost) inspectQueue(ctx context.Context, session string, pair *codexPair, checkTurn bool, header string) (snapshot codexSnapshot) {
	if session == "" || h.current() != session {
		return snapshot
	}
	limit, size := 3*time.Second, 2<<20
	if header != "" { // turns are slow to list, and can hold images
		limit, size = 10*time.Second, 16<<20
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer func() {
		snapshot.timeout = ctx.Err() == context.DeadlineExceeded
		if snapshot.timeout && snapshot.fail != "" {
			snapshot.fail = "timed out"
		}
	}()
	snapshot.fail = "codex app-server didn't start"
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--stdio")
	cmd.Dir = h.fallback.Cwd
	cmd.WaitDelay = codexWaitDelay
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
		return snapshot
	}

	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return snapshot
	}

	if err = cmd.Start(); err != nil {
		return snapshot
	}
	defer func() {
		in.Close()
		out.Close()
		_ = cmd.Wait()
	}()

	// WaitDelay only ends Wait. A child can hold the read below up too.
	defer context.AfterFunc(ctx, func() { out.Close() })()

	// Only the thread ID leaves the bridge. Don't log queue contents or
	// propagate them to either Birdie server.
	lines := bufio.NewScanner(io.LimitReader(out, int64(size)))
	lines.Buffer(nil, size)
	enc := json.NewEncoder(in)
	rpc := func(id int, method string, params any, result any) bool {
		snapshot.fail = method + " got no usable answer"
		if enc.Encode(map[string]any{"id": id, "method": method, "params": params}) != nil {
			return false
		}
		for lines.Scan() {
			var response struct {
				ID     int
				Result json.RawMessage
				Error  struct{ Code int }
			}
			if json.Unmarshal(lines.Bytes(), &response) != nil {
				return false
			}
			if response.ID == id {
				snapshot.fail = fmt.Sprintf("%s got error %d", method, response.Error.Code)
				if len(response.Result) > 0 && json.Unmarshal(response.Result, result) == nil {
					snapshot.fail = ""
				}
				return snapshot.fail == ""
			}
		}
		return false
	}
	init := map[string]any{
		"clientInfo":   map[string]string{"name": "birdie", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}
	if !rpc(1, "initialize", init, &struct{}{}) || enc.Encode(map[string]string{"method": "initialized"}) != nil {
		return snapshot
	}
	if checkTurn {
		var turns struct{ Data []codexTurn }
		args := map[string]any{"threadId": session, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"}
		if rpc(20, "thread/turns/list", args, &turns) && len(turns.Data) == 1 {
			snapshot.turn = turns.Data[0]
		}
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
			return snapshot
		}
		for _, item := range page.Data {
			if len(item.Input) != 1 {
				continue
			}
			part := item.Input[0]
			if part.Type != "text" || len(part.Elements) != 0 {
				continue
			}
			if part.Text == h.notice() || pair != nil && part.Text == h.notice()+latePeer {
				snapshot.own = true
			}
			if pair != nil {
				if part.Text == pair.otherNotice() || part.Text == pair.otherNotice()+latePeer {
					snapshot.peer = true
				}
				if part.Text == pair.notice() {
					snapshot.joint = true
				}
			}
			snapshot.found = snapshot.found || header != "" && strings.Contains(part.Text, header)
			if snapshot.found || header == "" && (snapshot.own || snapshot.joint) {
				return snapshot
			}
		}
		if page.NextCursor == "" {
			break
		}
		params["cursor"] = page.NextCursor
	}
	if header == "" {
		return snapshot
	}
	// An idle chat starts what it is given at once, which takes it off the
	// queue. Each queued input opens a turn, and a summary has a turn's opening.
	var turns struct {
		Data []struct {
			Items []struct {
				Type    string
				Content json.RawMessage
			}
		}
	}
	args := map[string]any{"threadId": session, "limit": 50, "sortDirection": "desc", "itemsView": "summary"}
	if !rpc(21, "thread/turns/list", args, &turns) {
		return snapshot
	}
	for _, turn := range turns.Data {
		for _, item := range turn.Items {
			var parts []struct{ Text string }
			if item.Type == "userMessage" && json.Unmarshal(item.Content, &parts) == nil {
				for _, part := range parts {
					snapshot.found = snapshot.found || strings.Contains(part.Text, header)
				}
			}
		}
	}
	return snapshot
}
