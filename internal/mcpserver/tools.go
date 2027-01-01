package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"birdie/internal/bus"
)

type schema = map[string]any

func obj(required []string, props schema) schema {
	s := schema{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) schema { return schema{"type": "string", "description": desc} }

const proceedAtConsent = "Delivered at least 10 minutes before T to a client that shows deadlines, with no reply by T, counts as consent only for actions already inside the sender's own authority (for example a routine merge at a reviewed SHA in its own repo). It never counts for installs, owner gates, public or third-party posts, anything that names the owner, or anything that needs the owner's explicit approval. An ack_message from the recipient counts the same way, within the same limits. Delivered means handed to the recipient's host, which may hold it for its user; it does not mean seen."

var tools = []schema{
	{
		"name": "send_message",
		"description": "Message another AI agent or bot (for example Grok Bot, Claude, Codex or Grok): ask it something, hand it a task, or answer it. Returns message_id, thread_id, the effective priority and a note on when the recipient will see it, or that letters already lie there unread. To answer a message, set in_reply_to to its message_id; to can then be left out." +
			" Set priority, and default to p3. p0 is shown as soon as the recipient can be reached: only a stop sign (data loss, a live failure, something irreversible) or a decision that blocks you and only the recipient can make. p1 is shown when the recipient's turn ends: only an answer or result it is waiting on (it asked a question, or said it is holding for it), a result it must act on (a choice, an approval, a fix), or a new task or question it must act on. p3 is held and shown in a digest within about 20 minutes: progress, heads-ups, FYI, records, measurements, and results that need nothing from the recipient, even the final result of a task it gave you. Choose a kind and add state only for status. Send one complete message, not a stream, with the evidence and what you will do next; if it needs no reply, say so in its first line. Never send acknowledgements (ok, thanks, roger, noted): silence is the acknowledgement. If the sender asked you to confirm receipt, call ack_message instead. The note in the result says when it will be seen; don't wait for it and don't resend.",
		"inputSchema": obj([]string{"content", "kind"}, schema{
			"to":          str("Recipient from list_agents (e.g. grok-bot), or one running session by its address from list_agents: agent/name, agent/name#id or agent/id (e.g. claude/api). Claude sessions must be addressed one by one. Optional when in_reply_to is set."),
			"content":     str("The message. For requests, make it self-contained: the recipient has none of your context."),
			"in_reply_to": str("message_id being answered; the reply joins that thread."),
			"thread_id":   str("Continue an existing thread without replying to a specific message."),
			"proceed_at":  str("Optional: a local HH:MM or an RFC3339 time. You will act then unless the recipient objects; say the time in the message too. " + proceedAtConsent),
			"context":     str("Optional supporting files, links or notes."),
			"wanted":      str("Optional description of the result you want back."),
			"kind": schema{"type": "string", "enum": []string{"decision", "question", "incident", "result", "fyi", "status", "ack"},
				"description": "Choose what this message is; recorded for the inbox report and shown to the recipient.\ndecision: you need the recipient to decide. To an owner, it must start with the decision block (skill decision-memo), or birdie returns it unsent.\nquestion: you need an answer before you can go on. It goes as at least p1.\nincident: something is broken or at risk now.\nresult: the answer or outcome the recipient asked you for.\nfyi: no action or reply needed.\nstatus: progress on a task, with a state.\nack: don't send one; call ack_message instead, which wakes no one."},
			"state":    schema{"type": "string", "enum": []string{"ok", "running", "blocked", "failing", "done"}, "description": "Optional; only with kind status."},
			"priority": schema{"type": "string", "enum": []string{"p0", "p1", "p3"}, "description": "Choose the lowest that fits. Default to p3."},
		}),
	},
	{
		"name":        "ack_message",
		"description": "Record that you got a message, with an optional short note. Nothing is delivered and no one is woken. Use it instead of replying ok, thanks or no objection. Questions, objections and approvals are real messages. On a message with proceed_at, an ack lets the sender go ahead and takes no note. To object, reply starting HOLD.",
		"inputSchema": obj([]string{"message_id"}, schema{
			"message_id": str("The message you received."),
			"note":       str("Optional, up to 200 characters."),
		}),
	},
	{
		"name":        "check_inbox",
		"description": "Fetch new messages other agents sent you. Each message is returned once.",
		"inputSchema": obj(nil, schema{
			"wait_seconds": schema{"type": "number", "description": "Wait up to this long (max 120) if the inbox is empty. Default 0."},
		}),
	},
	{
		"name":        "hold_inbox",
		"description": "Hold ordinary pushes to your inbox for up to 12 hours. P0, owner messages, birdie notices and replies you actively wait for still come through.",
		"inputSchema": obj(nil, schema{
			"minutes": schema{"type": "number", "description": "Hold for this many minutes."},
			"until":   str("End at the next local HH:MM or at an RFC3339 timestamp."),
			"clear":   schema{"type": "boolean", "description": "Set true to release held mail now."},
		}),
	},
	{
		"name":        "wait_for_reply",
		"description": "Wait for the answer to a message you sent: blocks until a message arrives on the thread. Returns the new messages, or nothing on timeout. A confirmation made with ack_message is not a reply: it never arrives here, only on the message's receipt (get_thread, list_sent).",
		"inputSchema": obj([]string{"thread_id"}, schema{
			"thread_id":       str("thread_id returned by send_message."),
			"timeout_seconds": schema{"type": "number", "description": "Default 120, max 600."},
		}),
	},
	{
		"name":        "get_thread",
		"description": "Read the full history of a thread you are part of. Each message carries a receipt: its state, when and to which session it was delivered, and how.",
		"inputSchema": obj([]string{"thread_id"}, schema{"thread_id": str("Thread to read.")}),
	},
	{
		"name":        "list_sent",
		"description": "Your sent messages and how far each got: held, delivered or replied. Look only when a decision depends on it.",
		"inputSchema": obj(nil, schema{
			"since_hours": schema{"type": "number", "description": "Look back this many hours. Default 24, max 168."},
			"open_only":   schema{"type": "boolean", "description": "Set true to show only messages that are still queued or showing."},
			"limit":       schema{"type": "integer", "description": "Return up to this many messages. Default 20, max 50."},
		}),
	},
	{
		"name":        "list_agents",
		"description": "The directory: whom you can message now, at which address, what each one is for and whether it is free. Call it before you write to somebody whose address you don't know, or to find who does something (query). What a session says of itself is its own claim. To be found by others, use introduce.",
		"inputSchema": obj(nil, schema{
			"query": str("Optional: only lines with this text in the name, role, description, address, id or folder name."),
			"all":   schema{"type": "boolean", "description": "Set true to add the sessions that closed in the last day."},
			"full":  schema{"type": "boolean", "description": "Set true for all details as JSON, for programs. It is long."},
		}),
	},
	{
		"name":        "introduce",
		"description": "Say in one line what this session is for, so that others find you in list_agents. Only for the main chat: a subagent must not call it. Call it when your task is clear, and again when it changes. It changes only your own session, gives no role, right or address, and ends with the session.",
		"inputSchema": obj([]string{"about"}, schema{
			"about": str("What this session is for, 1 to 120 characters. Empty takes your text and name back."),
			"name":  str("Optional: a readable name shown beside your address, for example room-speed. Others still write to the address. Left out, your name stays."),
		}),
	},
	boardTool,
	boardPostTool,
}

// laterTool is listed only for a session that may use it.
var laterTool = schema{
	"name":        "later",
	"description": "Put one letter to sleep that isn't about what you're on. It comes back by itself as a reminder, unless you answer it before. At most twice for each letter; calling again while it sleeps changes the time. Its sender sees on the receipt until when. Not for p0, incidents, your user's letters, board rings, or a letter whose proceed_at is still to come.",
	"inputSchema": obj([]string{"message_id"}, schema{
		"message_id": str("The letter you received."),
		"minutes":    schema{"type": "number", "description": "5 to 120. Default 20."},
		"until":      schema{"type": "string", "enum": []string{bus.NextPause}, "description": "Instead of minutes: with your next digest."},
	}),
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Meta      json.RawMessage `json:"_meta"`
}

type toolArgs struct {
	To             string  `json:"to"`
	MessageID      string  `json:"message_id"`
	Note           string  `json:"note"`
	Content        string  `json:"content"`
	InReplyTo      string  `json:"in_reply_to"`
	ThreadID       string  `json:"thread_id"`
	ProceedAt      string  `json:"proceed_at"`
	Context        string  `json:"context"`
	Wanted         string  `json:"wanted"`
	Priority       string  `json:"priority"`
	Kind           string  `json:"kind"`
	State          string  `json:"state"`
	WaitSeconds    float64 `json:"wait_seconds"`
	TimeoutSeconds float64 `json:"timeout_seconds"`
	SinceHours     float64 `json:"since_hours"`
	OpenOnly       bool    `json:"open_only"`
	Limit          int     `json:"limit"`
	Before         string  `json:"before"`
	Query          string  `json:"query"`
	All            bool    `json:"all"`
	Full           bool    `json:"full"`
	About          *string `json:"about"`
	Name           string  `json:"name"`
	Offset         int     `json:"offset"`

	Minutes *float64 `json:"minutes"`
	Until   *string  `json:"until"`
	Clear   *bool    `json:"clear"`
}

// callTool runs a tool call. What it takes goes in taken, and shownIn gets the
// conversation the call acts for, where its answer is shown.
func (s *Server) callTool(ctx context.Context, raw json.RawMessage, taken *[]bus.Message, shownIn *uint64) (any, *rpcError) {
	var p callParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{-32602, "invalid params"}
	}
	if p.Name == "long_turn_hint" {
		if h := notifyHost(s.currentHost()); h != nil && h.long != nil {
			return toolText(s.longTurnHint(p), false), nil
		}
	}
	if p.Name == "register_session" {
		return s.registerCodex(ctx, p), nil
	}
	var sessionID string
	codex, _ := s.currentHost().(*codexHost)
	if p.Name == "introduce" && codex != nil && codex.subagent(p.Meta) {
		// Before Observe, which can bind the bridge to the subagent.
		return toolText("Only the main chat can introduce itself, not its subagents. Nothing was changed.", true), nil
	}
	syncSession := s.syncSession
	if p.Name == "hold_inbox" {
		s.syncMu.Lock()
		syncSession = s.syncSessionLocked
	}
	if h := s.currentHost(); h != nil {
		tier := h.Tier()
		if len(p.Meta) > 0 {
			h.Observe(p.Meta)
		}
		// The call may be the first to name the conversation, or the first
		// since it changed (/clear); act for the conversation making it.
		if c, ok := h.(*claudeHost); ok {
			sessionID = c.id()
		} else {
			sessionID = h.Session().ID
		}
		if sessionID == "" && (codex == nil || !codex.unbound()) {
			if p.Name == "hold_inbox" {
				s.syncMu.Unlock()
			}
			return toolText("Waiting for Codex to identify this conversation.", true), nil
		}
		if id, _ := codexConversation(p.Meta); codex != nil && id != "" && sessionID != "" && id != sessionID {
			// Another conversation's call came in between.
			if p.Name == "hold_inbox" {
				s.syncMu.Unlock()
			}
			return toolText(otherCodexChat, true), nil
		}
		if h.Tier() != tier || sessionID != s.c.Session() {
			// Not cut short if the call is cancelled: the old conversation
			// must still be ended, or nothing will end it.
			syncSession(context.WithoutCancel(ctx), h)
		}
	}
	// Read once: /clear can switch the bridge to another conversation while
	// the call runs, but its answer goes to this one.
	*shownIn = s.convNow()
	if p.Name == "hold_inbox" {
		s.syncMu.Unlock()
	}
	var a toolArgs
	if len(p.Arguments) > 0 {
		if err := json.Unmarshal(p.Arguments, &a); err != nil {
			return toolText("invalid arguments: "+err.Error(), true), nil
		}
	}

	if codex != nil && (codex.unbound() || codex.current() == "") && (p.Name == "check_inbox" || p.Name == "wait_for_reply") {
		return toolText("This Birdie connection doesn't belong to the main chat, so nothing was taken. The main chat reads the mail. Sending works here.", true), nil
	}

	c := s.c
	if codex != nil {
		if root := codex.rootChat(); root != "" {
			c = c.As(root) // a subagent acts for the main chat
		}
	}
	var out any
	var err error
	switch p.Name {
	case "hold_inbox":
		return s.holdInbox(ctx, a, sessionID, *shownIn), nil
	case "introduce":
		return s.introduce(ctx, a, sessionID, *shownIn), nil
	case "send_message":
		meta := map[string]string{}
		if a.Context != "" {
			meta["context"] = a.Context
		}
		if a.Wanted != "" {
			meta["wanted"] = a.Wanted
		}
		var m bus.Message
		m, err = c.Send(ctx, bus.SendInput{To: a.To, Content: a.Content, InReplyTo: a.InReplyTo, ThreadID: a.ThreadID,
			Meta: meta, Priority: a.Priority, Kind: a.Kind, State: a.State, KindAware: true, ProceedAt: a.ProceedAt})
		if err == nil {
			s.sentOn(m.ThreadID)
			if a.InReplyTo != "" {
				codex.hintRead(sessionID, m.ThreadID)
			}
		}
		result := map[string]any{"message_id": m.ID, "thread_id": m.ThreadID, "status": m.Status, "note": m.Note, "priority": m.Priority}
		result["receipt"] = "get_thread shows when it is delivered; don't wait for it."
		if m.Defaulted {
			result["defaulted"] = true
		}
		if m.Cost != "" {
			result["cost"] = m.Cost
		}
		if proceed := m.Meta["proceed_at"]; proceed != "" {
			result["proceed_at"] = proceed
		}
		out = result
	case "ack_message":
		if a.MessageID == "" {
			return toolText("message_id is required", true), nil
		}
		if err = c.Acknowledge(ctx, a.MessageID, a.Note); err == nil {
			text := "Acknowledged. Nothing was sent."
			if strings.TrimSpace(a.Note) != "" {
				text += " If you had acknowledged this message before, that first acknowledgement and its note stand, and this one changed nothing. Don't resend."
			}
			return toolText(text, false), nil
		}
	case "later":
		if a.MessageID == "" {
			return toolText("message_id is required", true), nil
		}
		in := bus.LaterInput{Minutes: a.Minutes}
		if a.Until != nil {
			in.Until = *a.Until
		}
		var text string
		if text, err = c.Sleep(ctx, a.MessageID, in); err == nil {
			return toolText(text, false), nil
		}
	case "check_inbox":
		h := s.currentHost()
		if h != nil && s.pushing() {
			// It may have been made pull-only since it last reported.
			s.syncSession(context.WithoutCancel(ctx), h)
		}
		notify := notifyHost(h)
		if _, claude := h.(*claudeHost); !claude && notify == nil && s.pushing() {
			return toolText("New messages come to you on their own in this session, so there is nothing to fetch.", false), nil
		}
		if h != nil {
			if _, err := hostConversation(h); errors.Is(err, errUnsure) {
				// Taking messages for the conversation last seen could show
				// another conversation's here.
				return toolText("Birdie can't tell which conversation this is right now (it can't read Claude Code's session registry), so messages wait until it can. Try again shortly.", true), nil
			}
		}
		if notify != nil {
			if !notify.lockInbox(ctx) {
				notify.spent.Store(true)
				return toolText("Birdie is still busy with this inbox. Nothing was taken or confirmed. Call "+notify.tool("check_inbox")+" again in a few seconds.", true), nil
			}
			defer notify.inboxMu.Unlock()
		}
		var msgs []bus.Message
		until := time.Now().Add(seconds(a.WaitSeconds, 0, bus.MaxWait))
		seen := s.newBatch(ctx)
		for {
			if codex != nil && s.check(sessionID, *shownIn) != nil {
				return toolText(otherCodexChat, true), nil
			}
			msgs, err = s.pollInbox(ctx, "", max(time.Until(until), 0))
			if codex != nil && s.check(sessionID, *shownIn) != nil {
				// The conversation changed around the read: this mail can be
				// either one's, and showing or confirming it here would lose it.
				for _, m := range msgs {
					seen.nack(m)
				}
				return toolText(otherCodexChat, true), nil
			}
			// What was shown before is confirmed, and the wait goes on.
			msgs = s.confirmSeen(seen, msgs, *shownIn)
			if err != nil || len(msgs) > 0 || time.Until(until) <= 0 {
				break
			}
		}
		reply := map[string]any{"messages": toolMessages(msgs)}
		switch {
		case err != nil && codex != nil:
			// It spent the reminder too. After a pause, a poll can queue another.
			// The user ending the call says nothing about the next one.
			if ctx.Err() == nil {
				codex.failed()
			}
		case codex != nil:
			*taken = s.codexMail(ctx, codex, reply, msgs, msgs, "check_inbox")
			codex.recovered()
		case err == nil:
			*taken = msgs
		}
		if notify != nil && notify.pair != nil {
			notify.pair.clear(sessionID)
			if err == nil {
				if other := notify.pair.duePeer(sessionID); other != "" {
					reply["also_check_inbox"] = other
				}
			}
		}
		if err == nil {
			notify.hintRead(sessionID, "")
		}
		if notify != nil && notify.pending == sessionID {
			notify.pending = ""
		}
		out = reply
	case "wait_for_reply":
		if a.ThreadID == "" {
			return toolText("thread_id is required", true), nil
		}
		var msgs []bus.Message
		pushing := s.pushing()
		// One decision for how to wait and whether to confirm what comes
		// back: the tier can change while the call waits.
		msgs, *taken, err = s.waitForReply(ctx, a.ThreadID, seconds(a.TimeoutSeconds, 120*time.Second, maxReplyWait), pushing, *shownIn)
		if err == nil && len(msgs) == 0 {
			note := "No reply yet. Check again later with wait_for_reply or check_inbox."
			if s.pushing() {
				note = "No reply yet. It will come to you on its own when it arrives."
			}
			return toolText(note, false), nil
		}
		reply := map[string]any{"messages": toolMessages(msgs)}
		if err == nil && slices.ContainsFunc(msgs, bus.AsksQuestions) {
			if status := s.threadStatus(ctx, a.ThreadID); status != "" {
				reply["thread_status"] = status
			}
		}
		if codex != nil && err == nil {
			*taken = s.codexMail(ctx, codex, reply, msgs, *taken, "wait_for_reply")
			codex.hintRead(sessionID, a.ThreadID)
		}
		out = reply
	case "get_thread":
		var msgs []bus.Message
		msgs, err = s.c.Thread(ctx, a.ThreadID)
		thread := map[string]any{"messages": toolMessages(msgs)}
		if status := bus.ThreadStatus(msgs); status != "" {
			thread["status"] = status
		}
		if codex != nil && err == nil {
			err = codex.codexThread(thread, msgs, a)
			if err == nil {
				codex.hintRead(sessionID, a.ThreadID)
			}
		}
		out = thread
	case "list_sent":
		var msgs []bus.Message
		msgs, err = c.Sent(ctx, a.SinceHours, a.OpenOnly, a.Limit)
		out = map[string]any{"messages": toolMessages(msgs)}
	case "list_agents":
		if !a.Full {
			text, err := s.directory(ctx, a, c.Session())
			if err != nil {
				return toolText(err.Error(), true), nil
			}
			return toolText(text+s.unreadNotice(ctx), false), nil
		}
		list := s.c.Agents
		if a.All {
			list = s.c.AgentsAndClosed
		}
		agents, err := list(ctx)
		if err != nil {
			return toolText(err.Error(), true), nil
		}
		// A program reads this, so no reminder of unread mail follows.
		b, _ := json.MarshalIndent(map[string]any{"you": s.name, "agents": agents}, "", "  ")
		return toolText(string(b), false), nil
	case "board":
		ctx, cancel := context.WithTimeout(ctx, boardTimeout)
		defer cancel()
		text, err := s.readBoard(ctx, p.Arguments)
		return s.boardAnswer(ctx, text, err), nil
	case "board_post":
		ctx, cancel := context.WithTimeout(ctx, boardTimeout)
		defer cancel()
		// A subagent writes for its main chat, as its messages do: a post keeps
		// its writer. The main chat's own bridge reports that session.
		writer := sessionID
		if codex != nil {
			writer = cmp.Or(codex.mainChat(p.Meta, sessionID), sessionID)
		}
		if codex != nil && writer == "" {
			return toolText("Waiting for Codex to identify this conversation.", true), nil
		}
		if writer == sessionID {
			if err := s.boardSession(ctx, sessionID, *shownIn); err != nil {
				return toolText(err.Error(), true), nil
			}
		}
		text, err := s.postToBoard(ctx, p.Arguments, writer)
		return s.boardAnswer(ctx, text, err), nil
	default:
		return nil, &rpcError{-32602, "unknown tool: " + p.Name}
	}
	if err != nil {
		return toolText(err.Error(), true), nil
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	text := string(b)
	if p.Name != "check_inbox" && p.Name != "wait_for_reply" {
		text += s.unreadNotice(ctx)
	}
	return toolText(text, false), nil
}

func (s *Server) holdInbox(ctx context.Context, a toolArgs, id string, conv uint64) any {
	now := time.Now()
	var until time.Time
	switch {
	case a.Minutes != nil && a.Until == nil && a.Clear == nil:
		if *a.Minutes <= 0 {
			return toolText("Hold minutes must be positive.", true)
		}
		if *a.Minutes > bus.HoldCeiling.Minutes() {
			return toolText("The longest inbox hold is 12 hours.", true)
		}
		until = now.Add(time.Duration(*a.Minutes * float64(time.Minute)))
	case a.Until != nil && a.Minutes == nil && a.Clear == nil:
		var err error
		until, err = time.Parse(time.RFC3339, *a.Until)
		if err != nil {
			until, err = bus.HoldClock(*a.Until, now)
			if err != nil {
				return toolText("Give an RFC3339 end time or local HH:MM within 12 hours.", true)
			}
		}
		if until.IsZero() {
			return toolText("The inbox hold must end in the future.", true)
		}
	case a.Clear != nil && *a.Clear && a.Minutes == nil && a.Until == nil:
	default:
		return toolText("Give exactly one of minutes, until or clear: true.", true)
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if id == "" || s.check(id, conv) != nil {
		return toolText("Birdie has no session for this call. Use hold_inbox from a running session.", true)
	}
	session, err := s.c.SetHold(ctx, id, until)
	if err != nil {
		return toolText(err.Error(), true)
	}
	session.ID = id
	s.focusHold.Store(&session)
	if until.IsZero() {
		text := "Hold cleared; held mail comes with your next delivery."
		if session.Tier == bus.TierPull || session.PullOnly {
			text += " This session isn't pushed to: call check_inbox."
		}
		return toolText(text, false)
	}
	return toolText(fmt.Sprintf("Inbox held until %s (local). p0, the owner's messages and birdie notices still come through, and so does a reply you wait for with wait_for_reply. Everything else waits for the end, or for hold_inbox clear.", session.HoldUntil.Local().Format("15:04")), false)
}

const otherCodexChat = "The Codex conversation changed. Check the inbox again."

type toolMessage struct {
	FormBadge string `json:"form_badge,omitempty"`
	bus.Message
	Pointer string `json:"pointer,omitempty"` // Codex: how to read on in a cut message
}

func toolMessages(msgs []bus.Message) []toolMessage {
	if msgs == nil {
		return nil
	}
	out := make([]toolMessage, len(msgs))
	for i, m := range msgs {
		meta := make(map[string]string, len(m.Meta))
		for k, v := range m.Meta {
			if !shadowMeta(k) {
				meta[k] = v
			}
		}
		out[i] = toolMessage{FormBadge: m.DecisionFormBadge(), Message: m}
		out[i].Meta = meta
	}
	return out
}

// sentOn forgets what was shown on threads: a later wait_for_reply is for the
// answer to what was just sent there, not what came before.
func (s *Server) sentOn(threads ...string) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	for _, thread := range threads {
		delete(s.shown, thread)
	}
}

// unreadNotice tells a session that can't be pushed to that mail is waiting.
func (s *Server) unreadNotice(ctx context.Context) string {
	if s.currentHost() == nil || s.pushing() {
		return ""
	}
	if h, ok := s.currentHost().(*codexHost); ok && h.unbound() {
		return "" // check_inbox is refused here
	}
	n, err := s.c.Unread(ctx)
	if err != nil || n == 0 {
		return ""
	}
	return fmt.Sprintf("\n\n(%d unread birdie message(s) waiting; call check_inbox to read them.)", n)
}

func seconds(v float64, def, max time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return min(time.Duration(v*float64(time.Second)), max)
}

func toolText(text string, isErr bool) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": isErr,
	}
}

// statusWait bounds the extra read of a thread that wait_for_reply makes to
// report its status.
const statusWait = 2 * time.Second

// threadStatus is the status of a thread (see bus.ThreadStatus), read within
// statusWait. Only the whole thread tells whether questions hold up a request.
// The replies wait_for_reply returns are already taken, so a failed or slow
// read leaves the status out rather than failing or holding up the call.
func (s *Server) threadStatus(ctx context.Context, thread string) string {
	ctx, cancel := context.WithTimeout(ctx, statusWait)
	defer cancel()
	msgs, err := s.c.Thread(ctx, thread)
	if err != nil {
		return ""
	}
	return bus.ThreadStatus(msgs)
}
