package mcpserver

import (
	"context"
	"encoding/json"
)

var codexRegisterTool = schema{
	"name":        "register_session",
	"description": "Codex lifecycle hook. Register this conversation without opening the inbox. No arguments.",
	"inputSchema": schema{"type": "object", "properties": schema{}, "additionalProperties": false},
}

// Codex supplies the identity in MCP metadata. A lifecycle hook has no
// authority to choose a destination or switch an already bound bridge.
// Return empty hook JSON, never the unread notice appended by callTool.
func (s *Server) registerCodex(ctx context.Context, p callParams) any {
	h, ok := s.currentHost().(*codexHost)
	if !ok {
		return toolText("Only Codex can register this way.", true)
	}
	var args map[string]json.RawMessage
	if len(p.Arguments) > 0 && (json.Unmarshal(p.Arguments, &args) != nil || len(args) != 0) {
		return toolText("register_session takes no arguments.", true)
	}
	id, _ := codexConversation(p.Meta)
	if id == "" {
		return toolText("Codex did not identify this conversation.", true)
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	h.mu.Lock()
	if h.thread != "" && h.thread != id {
		h.mu.Unlock()
		return toolText("This bridge is already serving another conversation.", true)
	}
	h.mu.Unlock()
	h.Observe(p.Meta)
	if h.unbound() {
		s.syncSessionLocked(ctx, h)
		return toolText("This is a subagent's own bridge. Messages go to the main chat.", true)
	}
	// SessionStart and UserPromptSubmit can fire on the same turn.
	if s.c.Session() != id || !s.reported {
		s.syncSessionLocked(ctx, h)
		if !s.reported || s.c.Session() != id {
			return toolText("Birdie could not register this conversation. The bridge will retry.", true)
		}
	}
	return toolText("{}", false)
}
