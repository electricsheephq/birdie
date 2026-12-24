package mcpserver

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Claude Code's registry says busy until a session's background subagents end
// too, though a message starts a new turn as soon as the session's own turn is
// over. The session's transcript tells the two apart.

// turnQuiet is how long nothing may follow an end_turn before the turn counts
// as over. A turn can go on after one: a Stop hook sends it on, or the model
// adds to its answer, 12 seconds later at most in 1,097 finished turns.
const turnQuiet = 15 * time.Second

// transcriptTail is how much of the transcript's end is read. Transcripts grow
// to hundreds of megabytes.
const transcriptTail = 256 << 10

// settled is e, or e as idle since its turn ended when the registry says busy
// and the transcript says that the turn is over.
func (e claudeEntry) settled() claudeEntry {
	if e.Status != "busy" || e.StatusUpdatedAt <= 0 {
		return e
	}
	end, ok := lastTurnEnd(transcriptEnd(e.SessionID), e.SessionID)
	if ok && end.UnixMilli() > e.StatusUpdatedAt && time.Since(end) >= turnQuiet {
		e.Status, e.StatusUpdatedAt = "idle", end.UnixMilli()
	}
	return e
}

// lastTurnEnd is when conversation session's turn ended, if the last entry of
// its main conversation in tail, the end of a transcript, ends one. Whatever
// this doesn't know means no: the turn may be running.
func lastTurnEnd(tail []byte, session string) (time.Time, bool) {
	if !bytes.HasSuffix(tail, []byte("\n")) {
		return time.Time{}, false // an entry is being written
	}
	for len(tail) > 0 {
		tail = tail[:len(tail)-1]
		start := bytes.LastIndexByte(tail, '\n') + 1
		var d struct {
			Type        string          `json:"type"`
			UUID        string          `json:"uuid"`
			SessionID   string          `json:"sessionId"`
			Timestamp   string          `json:"timestamp"`
			IsSidechain bool            `json:"isSidechain"`
			Operation   string          `json:"operation"`
			Message     json.RawMessage `json:"message"`
		}
		if json.Unmarshal(tail[start:], &d) != nil || d.Type == "" || d.IsSidechain {
			return time.Time{}, false
		}
		tail = tail[:start]
		switch {
		case d.Type == "assistant":
			var m struct {
				StopReason string `json:"stop_reason"`
			}
			if json.Unmarshal(d.Message, &m) != nil || m.StopReason != "end_turn" || d.SessionID != session {
				return time.Time{}, false
			}
			end, err := time.Parse(time.RFC3339, d.Timestamp)
			return end, err == nil
		case d.Type == "system", d.Type == "attachment":
			// Notes on the turn that ended, such as a Stop hook's output. A
			// new turn starts with a user entry.
		case d.Type == "user", d.UUID != "", d.Operation == "enqueue":
			// A new turn, an unknown part of the conversation, or a message
			// that waits because the turn isn't over, as during a Stop hook.
			return time.Time{}, false
		}
		// Anything else is bookkeeping, not part of the conversation.
	}
	return time.Time{}, false
}

// transcriptEnd is the end of conversation session's transcript, from its
// first whole line, or nil if it can't be read.
func transcriptEnd(session string) []byte {
	if session == "" || filepath.Base(session) != session {
		return nil
	}
	// The folder's name comes from the directory the conversation started in,
	// by a rule of Claude Code's own, so look in each.
	projects := filepath.Join(claudeDir(), "projects")
	dirs, _ := os.ReadDir(projects)
	path := ""
	for _, dir := range dirs {
		p := filepath.Join(projects, dir.Name(), session+".jsonl")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if path != "" {
			return nil // two, and nothing says which is current
		}
		path = p
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	from := max(0, info.Size()-transcriptTail)
	tail := make([]byte, info.Size()-from)
	if _, err := f.ReadAt(tail, from); err != nil {
		return nil
	}
	if from > 0 {
		_, tail, _ = bytes.Cut(tail, []byte("\n"))
	}
	return tail
}
