package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"birdie/internal/bus"
)

// SessionInfo describes the conversation a bridge serves right now.
type SessionInfo struct {
	ID, Name, Cwd string
	// State is one of the bus.State values, or empty when the host can't tell.
	State    string
	ActiveAt time.Time
}

// Host is the agent program a bridge runs under. It knows which conversation
// the bridge serves and how to put a message in front of the model.
type Host interface {
	Session() SessionInfo
	// Tier says how soon the session sees a message right now.
	Tier() string
	// Push shows the message to the model of conversation session, the one
	// it was taken for. If the host now serves another conversation (after
	// /clear), it returns ErrOtherConversation and shows nothing. It is only
	// called at TierPush.
	Push(ctx context.Context, session string, m bus.Message) error
	// Observe sees the _meta of each tool call, which is the only place some
	// agents name their conversation.
	Observe(meta json.RawMessage)
}

// claimHost can submit several messages as one frame at a known position.
type claimHost interface {
	Host
	position() (string, error)
	pushClaim(ctx context.Context, session, at string, msgs []bus.Message) (shown, returned []bus.Message, err error)
}

// ErrOtherConversation is Push refusing a message taken for a conversation
// the host no longer serves.
var ErrOtherConversation = errors.New("the session has moved to another conversation")

// errUnsure is a host that can't tell which conversation it serves right now.
var errUnsure = errors.New("can't tell which conversation the session serves right now")

// HostOptions configure DetectHost.
type HostOptions struct {
	NeutralName bool
	ServerName  string
	// NoPush keeps messages from interrupting the session; they wait for
	// check_inbox.
	NoPush bool
}

// DetectHost picks the Host for the MCP client that started this bridge. The
// client's own name decides first, because environment variables are inherited
// when one agent starts another from its shell.
func DetectHost(client string, opts HostOptions) Host {
	name := strings.ToLower(client)
	switch {
	case strings.Contains(name, "codex"):
		h := &codexHost{noPush: opts.NoPush, neutral: opts.NeutralName, fallback: procSession(), inline: os.Getenv("BIRDIE_CODEX_DELIVERY") == "push"}
		if opts.ServerName != "birdie" && bus.ValidName(opts.ServerName) {
			h.serverName = opts.ServerName
		}
		if !h.inline && !h.noPush {
			h.pair = newCodexPair(h.serverName, os.Getenv("BIRDIE_CODEX_PAIR"))
			if os.Getenv("BIRDIE_CODEX_LONG_TURN") == "1" {
				h.long = &longTurn{}
			}
		}
		return h
	case opts.NeutralName:
		// An unexpected MCP client must never fall back to reporting a directory.
		return &plainHost{}
	case strings.Contains(name, "grok"):
		return &grokHost{fallback: procSession()}
	case strings.Contains(name, "claude"):
		return &claudeHost{noPush: opts.NoPush, fallback: procSession()}
	case os.Getenv("GROK_SESSION_ID") != "":
		return &grokHost{fallback: procSession()}
	case os.Getenv("CLAUDECODE") != "" || os.Getenv("CLAUDE_CODE_SESSION_ID") != "":
		return &claudeHost{noPush: opts.NoPush, fallback: procSession()}
	}
	return &plainHost{info: procSession()}
}

func procSession() SessionInfo {
	cwd, _ := os.Getwd()
	return SessionInfo{ID: procID(), Name: slug(filepath.Base(cwd)), Cwd: cwd}
}

// procID is the stand-in session id a bridge uses until its host names the
// conversation.
func procID() string { return fmt.Sprintf("proc-%d", os.Getpid()) }

// slugBad leaves dashes out of the kept characters, so a run of them and of
// anything else becomes one dash: "Plugin - Birdie" is plugin-birdie, not
// plugin---birdie.
var slugBad = regexp.MustCompile(`[^a-z0-9._]+`)

// slug turns a title or folder name into something usable in an address.
func slug(s string) string {
	s = strings.Trim(slugBad.ReplaceAllString(strings.ToLower(s), "-"), "-._")
	if len(s) > 48 {
		s = strings.TrimRight(s[:48], "-._")
	}
	return s
}

// plainHost is any other MCP client: tools work, and messages wait for check_inbox.
type plainHost struct{ info SessionInfo }

func (h *plainHost) Session() SessionInfo    { return h.info }
func (h *plainHost) Tier() string            { return bus.TierPull }
func (h *plainHost) Observe(json.RawMessage) {}
func (h *plainHost) Push(context.Context, string, bus.Message) error {
	return errors.New("this agent can't be pushed to")
}

// claudeHost is Claude Code. It keeps a registry entry for each running
// process, ~/.claude/sessions/<pid>.json, naming its conversation and inbox
// socket. The entry follows the conversation through /clear.
type claudeHost struct {
	noPush   bool
	fallback SessionInfo

	once sync.Once
	pid  int

	mu   sync.Mutex
	last *claudeEntry // the last entry read whole
	// failingSince is when reads started failing one after another, each
	// soon after the last (lastFailure), since the last whole read.
	failingSince, lastFailure time.Time
	// transcript is where conversation transcriptOf's transcript was found.
	transcript, transcriptOf string
}

// registryGrace is how long whole reads of the registry may fail before the
// session stops counting as push. A read cut short by a rewrite fails for a
// moment; one failing for longer means the registry can't be read, and then
// nothing says which conversation the process serves, so messages wait, for
// check_inbox too, until a whole read does (see conversation).
const registryGrace = 10 * time.Second

// failureGap is how close failed reads must come to count as one run. It is
// longer than the pump's slowest retry (5 s) while it can't tell, so an outage
// stays one run, and shorter than the 30 s between an idle session's reports,
// so two reads cut short by unrelated rewrites don't make one.
const failureGap = 6 * time.Second

type claudeEntry struct {
	SessionID       string `json:"sessionId"`
	Name            string `json:"name"`
	NameSource      string `json:"nameSource"`
	Cwd             string `json:"cwd"`
	Status          string `json:"status"`
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
	Socket          string `json:"messagingSocketPath"`
}

func claudeDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func claudeSessionPath(pid int) string {
	return filepath.Join(claudeDir(), "sessions", fmt.Sprintf("%d.json", pid))
}

// entry reads the process's registry entry. When the read fails or is cut
// short, as while Claude Code rewrites the entry at /clear, e is the last
// whole entry, if there was one. That keeps the session's identity steady:
// the environment would name the conversation the process started with. But
// a remembered entry can't say the conversation hasn't changed since, so sure
// is false then (see conversation).
func (h *claudeHost) entry() (e claudeEntry, ok, sure bool) {
	h.once.Do(func() { h.pid = claudeAncestor() })
	if h.pid == 0 {
		return claudeEntry{}, false, true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	b, err := os.ReadFile(claudeSessionPath(h.pid))
	if err != nil || json.Unmarshal(b, &e) != nil {
		if h.last == nil {
			return claudeEntry{}, false, true
		}
		// A failure long after the last one starts a new run: a read cut
		// short a while ago says nothing about the registry now.
		now := time.Now()
		if h.failingSince.IsZero() || now.Sub(h.lastFailure) > failureGap {
			h.failingSince = now
		}
		h.lastFailure = now
		return *h.last, true, false
	}
	h.last, h.failingSince, h.lastFailure = &e, time.Time{}, time.Time{}
	return e, true, true
}

// unreadable reports whether whole reads of the registry have failed for
// longer than registryGrace.
func (h *claudeHost) unreadable() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.failingSince.IsZero() && time.Since(h.failingSince) >= registryGrace
}

// conversation is the session's conversation as the registry says right now,
// or errUnsure when only a remembered entry says (see entry). With no
// registry entry at all, it is the conversation in the environment.
func (h *claudeHost) conversation() (string, error) {
	e, ok, sure := h.entry()
	if !sure {
		return "", errUnsure
	}
	return h.info(e, ok).ID, nil
}

func (h *claudeHost) Session() SessionInfo {
	e, ok, _ := h.entry()
	return h.info(h.settled(e), ok)
}

// id is Session's ID, without a look at the transcript.
func (h *claudeHost) id() string {
	e, ok, _ := h.entry()
	return h.info(e, ok).ID
}

// info is the session as registry entry e describes it.
func (h *claudeHost) info(e claudeEntry, ok bool) SessionInfo {
	info := h.fallback
	if id := os.Getenv("CLAUDE_CODE_SESSION_ID"); id != "" {
		info.ID = id
	}
	if !ok {
		return info
	}
	if e.SessionID != "" {
		info.ID = e.SessionID
	}
	if e.Cwd != "" {
		info.Cwd = e.Cwd
		info.Name = slug(filepath.Base(e.Cwd))
	}
	// A name someone chose wins. One Claude made up from the conversation is
	// long, so it only stands in when the folder gives nothing.
	if e.Name != "" && (e.NameSource != "auto" && e.NameSource != "derived" || info.Name == "") {
		info.Name = slug(e.Name)
	}
	info.State = claudeStates[e.Status]
	switch {
	case e.Status == "busy":
		info.ActiveAt = time.Now()
	case e.StatusUpdatedAt > 0:
		info.ActiveAt = time.UnixMilli(e.StatusUpdatedAt)
	}
	return info
}

// claudeStates maps the status in Claude Code's registry entry to the bus's.
var claudeStates = map[string]string{"busy": bus.StateBusy, "idle": bus.StateIdle, "waiting": bus.StateWaiting}

func (h *claudeHost) socket() string {
	e, _, _ := h.entry()
	return socketOf(e)
}

func socketOf(e claudeEntry) string {
	if s := os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"); s != "" {
		return s
	}
	return e.Socket
}

func (h *claudeHost) Tier() string {
	if h.noPush || runtime.GOOS == "windows" || h.socket() == "" || h.unreadable() {
		return bus.TierPull
	}
	return bus.TierPush
}

func (h *claudeHost) position() (string, error) {
	e, _, sure := h.entry()
	if !sure {
		return "", errUnsure
	}
	switch h.settled(e).Status {
	case "idle":
		return bus.Boundary, nil
	case "busy", "waiting":
		return bus.Midturn, nil
	default:
		return "", nil
	}
}

// Push writes a user frame to the session's inbox socket. No token is sent
// on purpose, so Claude Code can still hold peer messages for its user.
func (h *claudeHost) Push(ctx context.Context, session string, m bus.Message) error {
	_, _, err := h.pushClaim(ctx, session, "", []bus.Message{m})
	return err
}

const frameSeparator = "\n\n"
const digestHeader = "Digest: %d updates. Triage them: act only on what needs you"
const digestNoReply = "; most need no reply"

func (h *claudeHost) pushClaim(ctx context.Context, session, at string, msgs []bus.Message) (shown, returned []bus.Message, err error) {
	text := make([]string, len(msgs))
	for i, m := range msgs {
		text[i] = PushText(m)
	}
	e, err := h.pushEntry(session)
	if err != nil {
		return nil, nil, err
	}
	path := socketOf(e)
	if path == "" {
		return nil, nil, errors.New("no inbox socket")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	// The socket stays the same through /clear. Recheck the conversation
	// and turn after connecting and rendering, just before writing.
	e, err = h.pushEntry(session)
	if err != nil {
		return nil, nil, err
	}
	if socketOf(e) != path {
		return nil, nil, errUnsure
	}
	shown = msgs
	// Positioned claims put P0 first. A P0 batch is allowed at either
	// position, even if the recipient started a turn after the claim.
	p0 := len(msgs) > 0 && msgs[0].Priority == "p0"
	if at == bus.Boundary && !p0 && (h.settled(e).Status == "busy" || e.Status == "waiting") {
		shown = nil
		kept := text[:0]
		for i, m := range msgs {
			if m.Priority == "" {
				shown = append(shown, m)
				kept = append(kept, text[i])
			} else {
				returned = append(returned, m)
			}
		}
		text = kept
	}
	if len(shown) == 0 {
		return nil, returned, nil
	}
	text = claimFrame(shown, text, bus.MaxPushFrameBytes-len(asksLine(shown)))
	returned = append(returned, shown[len(text):]...)
	shown = shown[:len(text)]
	text[len(text)-1] += asksLine(shown)
	frame, err := encodeClaudeFrame(text)
	if err != nil {
		return nil, nil, err
	}
	if _, err = conn.Write(append(frame, '\n')); err != nil {
		return nil, nil, err
	}
	return shown, returned, nil
}

// claimFrame takes a nonempty claim, limits its prefix to the transport budget
// and counts only the digest entries that fit. It edits the rendered text in place.
func claimFrame(shown []bus.Message, text []string, limit int) []string {
	// Keep the claim in order. The first member always goes through,
	// and PushText already replaces individually oversized bodies.
	first := slices.IndexFunc(shown, func(m bus.Message) bool { return m.Digest })
	size := len(text[0])
	if first >= 0 {
		size += len(fmt.Sprintf(digestHeader+digestNoReply+".\n", digestCount(shown[first:])))
	}
	for i := 1; i < len(text); i++ {
		size += len(frameSeparator) + len(text[i])
		if size > limit {
			shown, text = shown[:i], text[:i]
			break
		}
	}
	if first >= 0 && first < len(shown) {
		header := fmt.Sprintf(digestHeader, digestCount(shown[first:]))
		if !slices.ContainsFunc(shown, func(m bus.Message) bool { return m.Meta["proceed_at"] != "" }) {
			header += digestNoReply
		}
		text[first] = header + ".\n" + text[first]
	}
	return text
}

// asksLine names the letters of one delivery that ask their reader something: in big deliveries
// questions got a direct answer less often than alone. It stands at the end, where the reader goes on.
func asksLine(shown []bus.Message) string {
	const fewest, most = 3, 10
	var asks []string
	for _, m := range shown {
		// Not a letter that only has a deadline: its sender goes on if nobody objects, and any reply stops that.
		kind := m.Meta["kind"]
		if !bus.IsSystemSender(m.From) && (m.Meta["wanted"] != "" || bus.AsksQuestions(m) || kind == "question" || (kind == "decision" && m.InReplyTo == "")) {
			asks = append(asks, m.ID+" from "+m.From)
		}
	}
	if len(shown) < fewest || len(asks) == 0 {
		return ""
	}
	n, more := len(asks), ""
	if n > most {
		asks, more = asks[:most], fmt.Sprintf(" and %d more", n-most)
	}
	return fmt.Sprintf("\n\n%d of these %d letters are marked as asking you something. Leave none of them without an answer, even if it is a short no: %s%s.", n, len(shown), strings.Join(asks, ", "), more)
}

func digestCount(msgs []bus.Message) (count int) {
	for _, m := range msgs {
		if m.Digest {
			count++
		}
	}
	return count
}

func (h *claudeHost) pushEntry(session string) (claudeEntry, error) {
	e, ok, sure := h.entry()
	if !sure {
		return claudeEntry{}, errUnsure
	}
	if h.info(e, ok).ID != session {
		return claudeEntry{}, ErrOtherConversation
	}
	return e, nil
}

func encodeClaudeFrame(text []string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]string{"role": "user", "content": strings.Join(text, frameSeparator)},
	})
}

func (h *claudeHost) Observe(json.RawMessage) {}

var claudeProcInfo = procInfo

func claudeAncestor() int {
	pid := os.Getppid()
	for depth := 0; depth < 8 && pid > 1; depth++ {
		// Background sessions can have registry entries under command names
		// that isClaudeCode doesn't recognize.
		if _, err := os.Stat(claudeSessionPath(pid)); err == nil {
			return pid
		}
		ppid, argv, err := claudeProcInfo(pid)
		if err != nil {
			return 0
		}
		// Stop at the nearest Claude Code even without an entry: going past
		// it could take an outer session's conversation and socket.
		if isClaudeCode(argv) {
			return pid
		}
		pid = ppid
	}
	return 0
}

// maxPushBytes is the longest message pushed into a conversation whole. A
// longer one is pushed as a pointer to read it with get_thread: a push that
// big can fail (and would be tried again and again ahead of everything
// after it), floods the conversation, and doesn't fit on a command line.
const maxPushBytes = 100 << 10

// PushText is what a push puts into a conversation for m.
func PushText(m bus.Message) string {
	return pushTextLimit(m, maxPushBytes, MessageText(m), "birdie")
}

// server names the MCP server whose tools the text sends the reader to.
func pushTextLimit(m bus.Message, limit int, text, server string) string {
	if m.ContentBytes > 0 || len(text) > limit {
		answer := ", and answer with"
		if quiet := noReplyNeeded(m); quiet != "" {
			answer = ". " + quiet + " To reply, use"
		}
		pointer := fmt.Sprintf("%s\nThis message is too long to show here (%d bytes). Read it with the %s get_thread tool%s send_message, in_reply_to %q.", messageHeader(m), max(m.ContentBytes, len(m.Content)), server, answer, m.ID)
		if via := m.SentVia(); via != "" {
			pointer += "\n" + defangMessage.Replace(via)
		}
		pointer += "\n</birdie-message>"
		if notes := triageNotes(m); notes != "" {
			pointer += "\n" + strings.TrimSuffix(notes, "\n")
		}
		if line := m.ProceedLine(); line != "" {
			pointer += "\n" + line
		}
		if triageInformation(m) {
			pointer += "\n" + informationFooter
		}
		if badge := m.DecisionFormBadge(); badge != "" {
			return badge + "\n" + pointer
		}
		return pointer
	}
	return text
}

// codexHost is Codex. Its bridge isn't told the conversation until a tool call
// names it, so a session becomes reachable by push after its first tool call.
// `codex queue` then adds to the thread and starts a turn if it is idle.
type codexHost struct {
	long       *longTurn // opt-in PostToolUse hint, with its own lock
	neutral    bool
	serverName string
	inline     bool
	inboxMu    sync.Mutex  // serialize the notify probe and check_inbox
	spent      atomic.Bool // a check_inbox that found inboxMu busy used the reminder up
	pending    string      // session with a queued reminder
	pendingAt  time.Time
	overdue    bool     // the reminder went unread for an hour
	stuck      bool     // and was still queued then, which was logged
	checkFails []string // why the queue check failed, as logged
	pair       *codexPair
	noPush     bool
	fallback   SessionInfo

	mu     sync.Mutex
	thread string

	root     string             // unbound: the chat whose subagent made the last call
	mains    map[string]string  // the main chat of each subagent that made a call
	retry    backoff            // after a failed queue or read, until a read works
	urgent   map[string]backoff // p0s whose push failed, by message id
	seen     int                // urgent mail that isn't news (see news)
	newestP0 int64              // when the newest p0 claimed was sent
}

func (h *codexHost) current() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.currentLocked()
}

func (h *codexHost) currentLocked() string {
	if h.neutral || h.thread != "" {
		return h.thread
	}
	return os.Getenv("CODEX_THREAD_ID")
}

// named reports whether a call, not the environment, said that this bridge
// serves conversation id.
func (h *codexHost) named(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.thread != "" && h.thread == id
}

func (h *codexHost) Session() SessionInfo {
	if h.unbound() {
		return SessionInfo{} // the chat has a bridge of its own
	}
	if h.neutral {
		// Keep the real working directory local for the queue subprocess.
		id := h.current()
		if id == "" {
			return SessionInfo{}
		}
		return SessionInfo{ID: id, Name: "codex-" + id[:min(len(id), 13)]}
	}
	info := h.fallback
	if t := h.current(); t != "" {
		info.ID = t
	}
	return info
}

// rootChat is the main chat, if this bridge belongs to one of its subagents.
func (h *codexHost) rootChat() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.root
}

// unbound says that this bridge belongs to a subagent, not to the main chat.
func (h *codexHost) unbound() bool { return h.rootChat() != "" }

func (h *codexHost) Tier() string {
	if h.noPush || h.unbound() || h.current() == "" {
		return bus.TierPull
	}
	if _, err := exec.LookPath("codex"); err != nil {
		return bus.TierPull
	}
	return bus.TierPush
}

// The CLI queues input behind the current turn, even for urgent messages.
// Use the bus's turn policy so a stream of updates can share one wakeup.
func (h *codexHost) position() (string, error) { return bus.Turn, nil }

func (h *codexHost) pushClaim(ctx context.Context, session, _ string, msgs []bus.Message) (shown, returned []bus.Message, err error) {
	limit := maxPushBytes
	if runtime.GOOS == "windows" {
		// Reserve room for UTF-16 command-line quoting, even for the first member.
		limit = 14 << 10
	}
	server := cmp.Or(h.serverName, "birdie")
	text := make([]string, len(msgs))
	for i, m := range msgs {
		body := strings.TrimSpace(strings.TrimPrefix(m.Content, "QUEUE TASK · "))
		quiet := m.Meta["kind"] == "result" && m.Priority != "p0" && m.Meta["wanted"] == "" && m.Meta["proceed_at"] == "" && strings.HasPrefix(body, "No reply needed.")
		text[i] = pushTextLimit(m, limit, messageText(m, quiet, server), server)
	}
	text = claimFrame(msgs, text, limit)
	frame := codexFrame(msgs[:len(text)], text)
	if h.serverName != "" {
		frame = "Birdie MCP server " + h.serverName + ". Use this server for replies.\n" + frame
	}
	if err := h.queue(ctx, session, frame); err != nil {
		if !errors.Is(err, ErrOtherConversation) {
			h.failed(msgs[:len(text)]...)
		}
		return nil, nil, err
	}
	h.recovered()
	if h.long != nil {
		h.long.queuedP0(session, msgs[:len(text)])
	}
	return msgs[:len(text)], msgs[len(text):], nil
}

// After sizing the frame, fold only authenticated, temporary offline notices.
// Every original stays in thread history. Never fold expired or failed mail,
// reports from peers, a missing default, messages outside the fitting prefix, or
// a notice that tells the sender of an urgent letter whom else to write to.
func codexFrame(msgs []bus.Message, text []string) string {
	parts := make([]string, 0, len(text))
	held := 0
	for i, m := range msgs {
		if bus.IsSystemSender(m.From) && m.Meta["notice"] == "held" && m.Meta["messages"] != "" &&
			!m.Digest && m.Priority != "p0" && !strings.Contains(m.Content, bus.CantWait) && (strings.HasPrefix(m.Content, bus.HeldNotice) || strings.HasPrefix(m.Content, bus.RecipientSessionEnded+":")) {
			held += 1 + strings.Count(m.Meta["messages"], ",")
			continue
		}
		parts = append(parts, text[i])
	}
	if held > 0 {
		noun := "messages"
		if held == 1 {
			noun = "message"
		}
		parts = append(parts, fmt.Sprintf("Birdie held %d %s for offline sessions and retries automatically. Check list_sent for details. No reply or resend needed.", held, noun))
	}
	return strings.Join(parts, frameSeparator)
}

func (h *codexHost) Push(ctx context.Context, session string, m bus.Message) error {
	_, _, err := h.pushClaim(ctx, session, bus.Turn, []bus.Message{m})
	return err
}

func (h *codexHost) queue(ctx context.Context, session, text string) error {
	if h.noPush {
		return errors.New("Codex push disabled")
	}
	thread := h.current()
	if thread == "" || thread != session {
		return ErrOtherConversation
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "queue", "--thread", thread, "--message", text)
	cmd.Dir = h.fallback.Cwd
	cmd.WaitDelay = codexWaitDelay
	// ErrWaitDelay is a success whose output a child process kept open.
	if out, err := cmd.CombinedOutput(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("codex queue: %w: %s", err, strings.TrimSpace(string(out)))
	}
	h.queueWorks()
	return nil
}

func (h *codexHost) Observe(meta json.RawMessage) { h.bind(meta, false) }

// bind makes the bridge serve the conversation that made a call. A hook can be
// late, so it doesn't switch a bridge that a call has bound to another one, and
// bind returns false. It can still tell that the bridge is a subagent's, if that
// was bound by its own thread id. Calls overlap, so all of this is one step.
func (h *codexHost) bind(meta json.RawMessage, hook bool) bool {
	id, thread, sub := codexCaller(meta)
	if id == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if hook && h.thread != "" && h.thread != id && !(sub && h.thread == thread) {
		return false
	}
	// A subagent can use its root chat's bridge. On a bridge of its own it must
	// not bind, also when a call named only its own thread before: two bridges
	// would remind one chat, and the first to exit end it.
	h.root = ""
	switch session, _ := codexIDs(meta); {
	case sub && h.mains == nil:
		h.mains = map[string]string{thread: id}
	case sub:
		h.mains[thread] = id
	case session != "":
		delete(h.mains, id) // it says that it is a main chat
	}
	if sub && h.currentLocked() != id {
		h.root = id
	} else {
		h.thread = id
	}
	return true
}

// mainChat is the main chat a call belongs to: the one it names, else that of
// the subagent it names, else of the subagent this bridge serves as session.
// It is "" if none is known.
func (h *codexHost) mainChat(meta json.RawMessage, session string) string {
	main, thread := codexIDs(meta)
	if main != "" {
		return main
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mains[cmp.Or(thread, session)]
}

// subagent reports whether a call comes from a chat's subagent, as far as the
// call or an earlier one on this bridge says. It remembers what the call says.
func (h *codexHost) subagent(meta json.RawMessage) bool {
	main, thread := codexIDs(meta)
	h.mu.Lock()
	defer h.mu.Unlock()
	if main != "" {
		sub := thread != "" && thread != main
		if sub {
			if h.mains == nil {
				h.mains = map[string]string{}
			}
			h.mains[thread] = main
		}
		return sub
	}
	return thread == "" && h.root != "" || h.mains[cmp.Or(thread, h.currentLocked())] != ""
}

// codexConversation is the root conversation that made a call, and whether the
// call came from one of its subagents, whose thread id differs.
func codexConversation(meta json.RawMessage) (id string, sub bool) {
	id, _, sub = codexCaller(meta)
	return id, sub
}

// codexCaller is codexConversation with the thread that made the call.
func codexCaller(meta json.RawMessage) (id, thread string, sub bool) {
	session, thread := codexIDs(meta)
	return cmp.Or(session, thread), thread, session != "" && thread != "" && session != thread
}

// codexIDs is what a call says about itself; either can be missing.
func codexIDs(meta json.RawMessage) (session, thread string) {
	var m struct {
		Turn struct {
			SessionID string `json:"session_id"`
			ThreadID  string `json:"thread_id"`
		} `json:"x-codex-turn-metadata"`
		SessionID string `json:"sessionId"`
		ThreadID  string `json:"threadId"`
	}
	if json.Unmarshal(meta, &m) != nil {
		return "", ""
	}
	return cmp.Or(m.Turn.SessionID, m.SessionID), cmp.Or(m.Turn.ThreadID, m.ThreadID)
}

// GrokHooksPath is where `birdie setup grok` puts its hooks.
func GrokHooksPath() string {
	dir := os.Getenv("GROK_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".grok")
	}
	return filepath.Join(dir, "hooks", "birdie.json")
}

// grokHost is the Grok CLI. With the hooks from `birdie setup grok`, it sees
// messages at its next tool call or end of turn. Nothing wakes an idle session.
type grokHost struct{ fallback SessionInfo }

func (h *grokHost) Session() SessionInfo {
	info := h.fallback
	if id := os.Getenv("GROK_SESSION_ID"); id != "" {
		info.ID = id
	}
	return info
}

func (h *grokHost) Tier() string {
	if _, err := os.Stat(GrokHooksPath()); err == nil {
		return bus.TierTurn
	}
	return bus.TierPull
}

func (h *grokHost) Observe(json.RawMessage) {}
func (h *grokHost) Push(context.Context, string, bus.Message) error {
	return errors.New("grok sessions get messages through hooks")
}
