package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"birdie/internal/bus"
)

// codexPage is the most bytes an answer to Codex may have, counted on its final
// text. Codex cuts the middle out of a longer one before the model sees it, so
// mail in there would be confirmed unread. Any four bytes are a token to it, and
// (rust-v0.180.0-alpha.5.1, core/src/tools/context.rs and code_mode/mod.rs) a call
// may return 10,000 tokens plus 20%, 48,000 bytes, or 12,000 bytes on a model it
// doesn't know. In code mode, as on most current models, one script may print
// 40,000 bytes, and printing an answer escapes it again, which can double it.
// 10,000 bytes fit all of these, even with two inboxes read in one script. A
// lower limit that the user or the script sets isn't covered.
const codexPage = 10_000

// codexTools is the catalog for Codex, where get_thread answers in pages. Other
// hosts share the entries of tools, so the changed one is a copy.
func codexTools() []schema {
	catalog := append(slices.Clip(tools), codexRegisterTool)
	i := slices.IndexFunc(catalog, func(t schema) bool { return t["name"] == "get_thread" })
	catalog[i] = maps.Clone(catalog[i])
	catalog[i]["description"] = tools[i]["description"].(string) + " A long thread comes in parts, newest messages first; each answer says how to read on."
	catalog[i]["inputSchema"] = obj([]string{"thread_id"}, schema{
		"thread_id":  str("Thread to read."),
		"before":     str("Optional message_id: read the messages before it."),
		"message_id": str("Optional: read only this message."),
		"offset":     schema{"type": "integer", "description": "Optional, with message_id: the byte to start from."},
	})
	return catalog
}

// tool is a tool's name as this chat has to call it.
func (h *codexHost) tool(name string) string {
	return strings.TrimPrefix(h.server()+"."+name, ".")
}

// server is the name to show for this bridge's server, if the chat has two. The
// default one has no name of its own, but beside another it needs one.
func (h *codexHost) server() string {
	if h.pair != nil {
		return cmp.Or(h.serverName, "birdie")
	}
	return h.serverName
}

// fits leaves room for the notice callTool can add below an answer.
func fits(reply map[string]any) bool {
	b, _ := json.MarshalIndent(reply, "", "  ")
	return len(b) <= codexPage-150
}

// fillPage puts as many of msgs into reply as fit, the first or the newest, and
// returns those. reply[key] gets a note about the rest. One too long alone is cut.
func (h *codexHost) fillPage(reply map[string]any, msgs []bus.Message, newest bool, key string, note func(shown []bus.Message) string) (shown []bus.Message) {
	try := func(n int) bool {
		delete(reply, key)
		shown = msgs[:n]
		if newest {
			shown = msgs[len(msgs)-n:]
		}
		reply["messages"] = toolMessages(shown)
		if n < len(msgs) {
			reply[key] = note(shown)
		}
		return fits(reply)
	}
	n := min(1, len(msgs))
	for n < len(msgs) && try(n+1) {
		n++
	}
	if !try(n) {
		h.cutMessage(reply, shown[0], 0, !newest)
	}
	return shown
}

// cutMessage shows m alone, from byte from as far as it fits, and how to read
// on. inbox adds the pointer a long pushed message has.
func (h *codexHost) cutMessage(reply map[string]any, m bus.Message, from int, inbox bool) {
	// Meta that is long, such as context, joins the text, to be read on too. So
	// does what would leave the text no room. Offsets count on every page of m
	// making the same choice, so it looks at nothing but m.
	const long, room = 200, 3000
	meta, used := map[string]string{}, 0
	for _, k := range slices.Sorted(maps.Keys(m.Meta)) {
		if shadowMeta(k) {
			continue
		}
		v := m.Meta[k]
		line, _ := json.MarshalIndent(map[string]string{k: v}, "      ", "  ")
		if len(v) > long || used+len(line) > room {
			m.Content += "\n\n" + k + ":\n" + v
			continue
		}
		meta[k], used = v, used+len(line)
	}
	text, whole := m.Content, m.ContentBytes
	from = min(max(from, 0), len(text))
	for from > 0 && from < len(text) && !utf8.RuneStart(text[from]) {
		from--
	}
	pointer := ""
	if inbox {
		pointer = pushTextLimit(m, 0, text, cmp.Or(h.serverName, "birdie")) + "\n"
	}
	try := func(end int) bool {
		for end > from && end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		m.Content = text[from:end]
		part := toolMessages([]bus.Message{m})
		part[0].Meta = meta
		if end < len(text) {
			part[0].ContentBytes = len(text)
			part[0].Pointer = pointer + fmt.Sprintf("Bytes %d to %d of %d. To read on, call %s with thread_id %q, message_id %q, offset %d.", from, end, len(text), h.tool("get_thread"), m.ThreadID, m.ID, end)
			if whole > 0 { // text only stands for a longer body, so its bytes aren't that body's
				part[0].ContentBytes = whole
				part[0].Pointer = pointer + fmt.Sprintf("Cut here too. To read it from the start, call %s with thread_id %q, message_id %q, offset 0.", h.tool("get_thread"), m.ThreadID, m.ID)
			}
		}
		reply["messages"] = part
		return fits(reply)
	}
	if try(len(text)) {
		return
	}
	// Escaping can make text six times as long, so measure the real answer.
	try(from + sort.Search(min(len(text)-from, codexPage), func(n int) bool { return !try(from + n + 1) }))
}

// codexMail puts what a call read into reply, up to a page, and returns which of
// took, the messages it claimed, are shown. The others go back unconfirmed.
func (s *Server) codexMail(ctx context.Context, h *codexHost, reply map[string]any, msgs, took []bus.Message, again string) (taken []bus.Message) {
	shown := h.fillPage(reply, msgs, false, "waiting", func(shown []bus.Message) string {
		urgent := ""
		if n := len(slices.DeleteFunc(slices.Clone(msgs[len(shown):]), func(m bus.Message) bool { return m.Priority != "p0" })); n > 0 {
			urgent = fmt.Sprintf(" (%d of them p0)", n)
		}
		return fmt.Sprintf("At least %d more waiting%s, not shown or confirmed yet. Call %s again.", len(msgs)-len(shown), urgent, h.tool(again))
	})
	b := s.newBatch(ctx)
	for i, m := range msgs {
		claimed := slices.ContainsFunc(took, func(t bus.Message) bool { return t.ID == m.ID })
		switch {
		case claimed && i < len(shown):
			taken = append(taken, m)
		case claimed:
			b.nack(m)
		case i >= len(shown): // pushed before: leave it for the next wait_for_reply
			s.waitMu.Lock()
			s.shown[m.ThreadID] = append(s.shown[m.ThreadID], m)
			s.waitMu.Unlock()
		}
	}
	return taken
}

// codexThread puts the part of a thread that the call asked for into reply.
func (h *codexHost) codexThread(reply map[string]any, msgs []bus.Message, a toolArgs) error {
	if id := a.MessageID + a.Before; id != "" {
		i := slices.IndexFunc(msgs, func(m bus.Message) bool { return m.ID == id })
		if i < 0 || i == 0 && a.Before != "" {
			return fmt.Errorf("there is no message to show for %q in this thread", id)
		}
		if a.MessageID != "" {
			h.cutMessage(reply, msgs[i], a.Offset, false)
			return nil
		}
		msgs = msgs[:i]
	}
	h.fillPage(reply, msgs, true, "older", func(shown []bus.Message) string {
		return fmt.Sprintf("%d older messages left out. To read them, call %s with thread_id %q, before %q.", len(msgs)-len(shown), h.tool("get_thread"), a.ThreadID, shown[0].ID)
	})
	return nil
}
