package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Claude Code's registry says busy until a session's background subagents end
// too, though a message starts a new turn as soon as the session's own turn is
// over. The session's transcript tells the two apart.

// turnQuiet is how long nothing may follow an end_turn before the turn counts
// as over. A turn can go on after one: its last answer is still growing, 25.4
// seconds later at most in 36,398 finished turns, or a Stop hook sends it on.
const turnQuiet = 30 * time.Second

// transcriptTail is how much of the transcript's end is read. Transcripts grow
// to hundreds of megabytes.
const transcriptTail = 256 << 10

// settled is e, or e as idle since its turn ended when the registry says busy
// and the transcript says that the turn is over.
func (h *claudeHost) settled(e claudeEntry) claudeEntry {
	if e.Status != "busy" || e.StatusUpdatedAt <= 0 {
		return e
	}
	end, ok := lastTurnEnd(h.transcriptEnd(e.SessionID), e.SessionID)
	if ok && end.UnixMilli() > e.StatusUpdatedAt && time.Since(end) >= turnQuiet {
		e.Status, e.StatusUpdatedAt = "idle", end.UnixMilli()
	}
	return e
}

// lastTurnEnd is when conversation session's turn ended, if the last entry of
// its main conversation in tail, the end of a transcript, ends one. Whatever
// this doesn't know means no: the turn may be running.
func lastTurnEnd(tail []byte, session string) (time.Time, bool) {
	removed := 0 // messages taken back out of Claude Code's queue
	for len(tail) > 0 {
		// Without the newline. An entry still being written has none, and
		// isn't JSON after this.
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
		case d.Operation == "remove":
			removed++
		case d.Operation == "enqueue" && removed > 0:
			removed--
		case d.Type == "user", d.UUID != "", d.Operation == "enqueue", d.Operation == "dequeue":
			// A new turn, an unknown part of the conversation, or a message
			// that starts one or waits because the turn isn't over, as during
			// a Stop hook.
			return time.Time{}, false
		}
		// Anything else is bookkeeping, not part of the conversation.
	}
	return time.Time{}, false
}

// transcriptEnd is the end of conversation session's transcript, or nil if it
// can't be read. It can start inside an entry, which then isn't JSON.
func (h *claudeHost) transcriptEnd(session string) []byte {
	f, err := h.openTranscript(session)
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
	return tail
}

// openTranscript opens conversation session's transcript. It looks for the
// file only when the conversation changed or the file is gone.
func (h *claudeHost) openTranscript(session string) (*os.File, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.transcriptOf != session {
		h.transcriptOf, h.transcript = session, ""
	}
	f, err := os.Open(h.transcript)
	if errors.Is(err, fs.ErrNotExist) {
		h.transcript = findTranscript(session)
		f, err = os.Open(h.transcript)
	}
	return f, err
}

// findTranscript is the path of conversation session's transcript, or empty.
// The folder's name comes from the directory the conversation started in, by a
// rule of Claude Code's own, so it looks in each.
func findTranscript(session string) (path string) {
	if session == "" || filepath.Base(session) != session {
		return ""
	}
	projects := filepath.Join(claudeDir(), "projects")
	dirs, _ := os.ReadDir(projects)
	for _, dir := range dirs {
		p := filepath.Join(projects, dir.Name(), session+".jsonl")
		if !dir.IsDir() { // nor a link to one
			continue
		}
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if path != "" {
			return "" // two, and nothing says which is current
		}
		path = p
	}
	return path
}
