package bus

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	// MaxRequestBytes bounds one request to the bus, so a runaway sender
	// can't exhaust its memory. Messages themselves have no size limit; this
	// is far beyond any an agent writes.
	MaxRequestBytes = 256 << 20
	// MaxBatchBytes bounds the content one inbox claim returns, so a batch of
	// long messages can't fill memory. The first message is always taken,
	// however long.
	MaxBatchBytes  = 16 << 20
	MaxWait        = 2 * time.Minute
	inboxBatch     = 50
	maxAttempts    = 8
	deliverTimeout = 30 * time.Second
	sweepInterval  = 5 * time.Second

	// SessionTTL is how long a session counts as running after it last
	// reported. Sessions report every SessionBeat.
	SessionTTL  = 90 * time.Second
	SessionBeat = 30 * time.Second
	// RestartGrace is how long a session may be away before the senders of its
	// held mail hear of it. Most restarts are over by then.
	RestartGrace = 5 * time.Minute
	// SessionRetention is how long a session is listed after it stops.
	SessionRetention = 24 * time.Hour
	// DefaultHoldFor is how long a message waits for a session that stopped
	// to come back, before it expires: counted from when the session stopped,
	// or from the send if that was later.
	DefaultHoldFor = 7 * 24 * time.Hour
	// expireEvery is how often the bus looks for held messages to expire.
	expireEvery = time.Minute
	// SessionKeep is how long a session is remembered after it stops, so a
	// message addressed to its id is refused rather than given to another
	// session with that name.
	SessionKeep    = 30 * 24 * time.Hour
	maxBranchBytes = 255
	shortID        = 13 // for Codex's ids, which begin with the time, this is the millisecond

	// DefaultLoopLimit messages from one agent to another within LoopWindow
	// probably means they are stuck answering each other.
	DefaultLoopLimit = 12
	LoopWindow       = 10 * time.Minute

	noticeKey = "notice"
	// HeldNotice starts the notice about mail held for a session that is away.
	HeldNotice = "Not lost: "
	// CantWait starts the sentence that names somebody else to write to.
	CantWait         = "If it can't wait:"
	noticeUnanswered = "unanswered"
	noticeSilent     = "not_answered" // shown in a turn that ended normally: silence still counts at a deadline
)

const (
	DigestEvery = 20 * time.Minute
	MinDigest   = 10 * time.Minute
	MaxDigest   = 50 * time.Minute
	QuietGap    = 5 * time.Minute
	Valve       = 40 * time.Minute
	CacheIdle   = 50 * time.Minute
	HoldCeiling = 12 * time.Hour
	// IdleRelease is the longest a held message waits for an idle turn host: past it,
	// the message starts the host's next turn even though that turn is a cold wake.
	// An active host keeps its digest.
	IdleRelease = time.Hour
	Coalesce    = 3 * time.Second
	CoalesceMax = 10 * time.Second
)

type claimPosition struct {
	at        string
	digest    time.Duration
	triage    bool
	ownerAt   time.Time
	ownerBusy bool
}

type Bus struct {
	// Now, when set before use, supplies the clock for inbox and session times.
	Now        func() time.Time
	store      Store
	deliverers map[string]Deliverer
	log        *slog.Logger
	// LoopLimit overrides DefaultLoopLimit; negative turns the check off.
	LoopLimit int
	// HoldFor overrides DefaultHoldFor.
	HoldFor time.Duration
	// QuietFor overrides how long the bus listens, after it starts or the
	// machine wakes, before it takes a session it hasn't heard from as
	// stopped or expires anything: SessionTTL, long enough for every running
	// session to report. Negative means not at all.
	QuietFor time.Duration
	// HeldGrace overrides RestartGrace for tests; negative means none.
	HeldGrace time.Duration
	// UnpinnedGrace overrides how long mail for no session, for an agent that
	// needs one, waits before it counts as held: DefaultUnpinnedGrace, so a
	// session waiting on its thread takes it first. Negative means none.
	UnpinnedGrace time.Duration
	listening     atomic.Pointer[listening]
	lastExpire    time.Time

	replyMu      sync.Mutex
	boardMu      sync.Mutex
	mu           sync.Mutex
	positions    map[[2]string]claimPosition
	waiters      map[string]map[chan struct{}]struct{}
	kick         chan struct{}
	decisionKick chan struct{}
	watch        watchers
}

func New(s Store, log *slog.Logger, ds ...Deliverer) *Bus {
	b := &Bus{
		store:        s,
		deliverers:   make(map[string]Deliverer),
		log:          log,
		positions:    make(map[[2]string]claimPosition),
		waiters:      make(map[string]map[chan struct{}]struct{}),
		kick:         make(chan struct{}, 1),
		decisionKick: make(chan struct{}, 1),
	}
	now := time.Now()
	l := &listening{since: now}
	// Nothing can have reported to this bus yet.
	if t, err := s.LastSeenBefore(context.Background(), now); err == nil {
		l.heard = t
	}
	b.listening.Store(l)
	for _, d := range ds {
		b.deliverers[d.Kind()] = d
	}
	return b
}

func (b *Bus) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func NewToken() string { return "ab_" + randHex(32) }

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (b *Bus) Authenticate(ctx context.Context, token string) (Agent, error) {
	if token == "" {
		return Agent{}, ErrUnauthorized
	}
	a, err := b.store.AgentByTokenHash(ctx, HashToken(token))
	if errors.Is(err, ErrNotFound) {
		return Agent{}, ErrUnauthorized
	}
	return a, err
}

// Agents lists every agent with its running sessions and stopped sessions with held mail.
func (b *Bus) Agents(ctx context.Context) ([]Agent, error) {
	return b.listAgents(ctx, false, false)
}

// AgentsWithRecentSessions lists every agent with its sessions from the last
// day, as RecentSessions returns them.
func (b *Bus) AgentsWithRecentSessions(ctx context.Context) ([]Agent, error) {
	return b.listAgents(ctx, true, false)
}

// AgentsWithClosedSessions is Agents with all sessions that stopped in the last day.
func (b *Bus) AgentsWithClosedSessions(ctx context.Context) ([]Agent, error) {
	return b.listAgents(ctx, false, true)
}

func (b *Bus) listAgents(ctx context.Context, recent, closed bool) ([]Agent, error) {
	agents, err := b.store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	now := b.now().Truncate(time.Millisecond)
	queued, err := b.store.QueuedBySession(ctx, now, now.Add(-b.holdFor()))
	if err != nil {
		return nil, err
	}
	var since time.Time
	if recent {
		since = now.Add(-SessionRetention)
	}
	for i := range agents {
		if agents[i].Delivery != DeliveryPull {
			continue
		}
		picks := PicksSession(agents[i])
		agents[i].PicksSession = &picks
		sessions, err := b.recentSessions(ctx, agents[i], now, since)
		if err != nil {
			return nil, err
		}
		unpinned := queued[[2]string{agents[i].Name, ""}]
		for _, s := range sessions {
			s.Held = queued[[2]string{s.Agent, s.ID}]
			if s.Default {
				s.Held += unpinned
				unpinned = 0
			}
			if !recent && !s.Running && s.Held == 0 && !(closed && s.LastSeen.After(now.Add(-SessionRetention))) {
				continue
			}
			s.Warm = s.Running && s.cacheWarm(now)
			if !recent { // only then sessions are all that birdie knows
				s.ShortAddress = shortAddress(agents[i], s, sessions)
			}
			s.DeliveryNote = sessionDeliveryNote(s, now)
			if s.HoldUntil.After(now) {
				s.DeliveryNote += ", hold until " + s.HoldUntil.Local().Format("15:04")
			}
			agents[i].Sessions = append(agents[i].Sessions, s)
		}
		if unpinned > 0 {
			agents[i].Held = unpinned
			agents[i].DeliveryNote = fmt.Sprintf("%s: %d held for its next session", agents[i].Name, unpinned)
		}
	}
	return agents, nil
}

func sessionDeliveryNote(s Session, now time.Time) string {
	switch {
	case !s.Running && s.Held > 0:
		return fmt.Sprintf("not running; %d held, delivered when it comes back", s.Held)
	case !s.Running:
		return "not running"
	case s.Warm:
		return "warm"
	}
	idle := now.Sub(s.ActiveAt)
	if idle >= time.Hour {
		return fmt.Sprintf("cold (idle %d h)", idle/time.Hour)
	}
	return fmt.Sprintf("cold (idle %d min)", idle/time.Minute)
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// shortAddress is addressOf with only as much of the id as no other known
// session of a starts with. findSession refuses it once s has stopped.
// Only a UUID is cut: another id can itself be the start of a longer one.
func shortAddress(a Agent, s Session, known []Session) string {
	if !uuid.MatchString(s.ID) {
		return addressOf(a, s)
	}
	n := min(shortID, len(s.ID))
	for _, other := range known {
		for other.ID != s.ID && n < len(s.ID) && strings.HasPrefix(other.ID, s.ID[:n]) {
			n++
		}
	}
	if s.Name != "" {
		s.ID = s.ID[:n]
	}
	return addressOf(a, s)
}

// Sessions returns the agent's running sessions, with its default marked.
func (b *Bus) Sessions(ctx context.Context, a Agent) ([]Session, error) {
	live, err := b.store.LiveSessions(ctx, a.Name, b.now().Add(-SessionTTL))
	if err != nil {
		return nil, err
	}
	if d := defaultSession(live, a); d != nil {
		d.Default = true
	}
	for i := range live {
		live[i].Address = addressOf(a, live[i])
	}
	return live, nil
}

// RecentSessions returns the agent's sessions from the last day: the running
// ones as Sessions returns them, then the ones that stopped, latest first.
func (b *Bus) RecentSessions(ctx context.Context, a Agent) ([]Session, error) {
	now := b.now()
	return b.recentSessions(ctx, a, now, now.Add(-SessionRetention))
}

func (b *Bus) recentSessions(ctx context.Context, a Agent, now, since time.Time) ([]Session, error) {
	all, err := b.store.RecentSessions(ctx, a.Name, since)
	if err != nil {
		return nil, err
	}
	var live, stopped []Session
	for _, s := range all {
		s.Running = s.Live(now)
		if s.Running {
			live = append(live, s)
		} else {
			stopped = append(stopped, s)
		}
	}
	if d := defaultSession(live, a); d != nil {
		d.Default = true
	}
	slices.SortStableFunc(stopped, func(x, y Session) int { return y.StoppedAt().Compare(x.StoppedAt()) })
	all = append(live, stopped...)
	for i := range all {
		all[i].Address = addressOf(a, all[i])
	}
	return all, nil
}

// defaultSession picks the session of a that takes new conversations: the
// one with the name the user chose (the most recently active, if several
// have it), else, if the agent picks one itself (see
// PicksSession), the one that can see messages soonest, most recently active
// first. It returns nil if there are none.
func defaultSession(live []Session, a Agent) *Session {
	chosen := a.Config["default_session"]
	auto := PicksSession(a)
	var best *Session
	for i := range live {
		s := &live[i]
		if chosen != "" && s.Name == chosen && (best == nil || s.ActiveAt.After(best.ActiveAt)) {
			best = s
		}
	}
	if best != nil || !auto {
		return best
	}
	for i := range live {
		s := &live[i]
		if best == nil || tierRank(s.Tier) > tierRank(best.Tier) ||
			(tierRank(s.Tier) == tierRank(best.Tier) && s.ActiveAt.After(best.ActiveAt)) {
			best = s
		}
	}
	return best
}

// noAutoDefault lists agents that, unless told otherwise, don't pick a session
// for a message addressed to the agent alone. Their sessions are unrelated
// conversations, often many at once, and a message landing in the wrong one
// interrupts it and costs it context.
var noAutoDefault = map[string]bool{"claude": true}

// PicksSession reports whether a message addressed to agent a alone, not to
// one of its sessions, may go to the session a picks itself: the most
// recently active one. Config["fallback"] "on" or "off" says; the default is
// on, except for the agents in noAutoDefault. A session the user chose with
// `birdie session default` takes such messages either way.
func PicksSession(a Agent) bool {
	switch a.Config["fallback"] {
	case "on":
		return true
	case "off":
		return false
	}
	return !noAutoDefault[a.Name]
}

func tierRank(tier string) int {
	switch tier {
	case TierPush:
		return 2
	case TierTurn:
		return 1
	}
	return 0
}

// ReportSession records that a session is running.
func (b *Bus) ReportSession(ctx context.Context, agent, id string, in SessionInput) error {
	if !sessionPattern.MatchString(id) {
		return fmt.Errorf("%w: bad session id %q", ErrInvalid, id)
	}
	if in.Name != "" && !sessionPattern.MatchString(in.Name) {
		return fmt.Errorf("%w: bad session name %q", ErrInvalid, in.Name)
	}
	for _, other := range []string{in.Replaces, in.Follows} {
		if other != "" && !sessionPattern.MatchString(other) {
			return fmt.Errorf("%w: bad session id %q", ErrInvalid, other)
		}
	}
	switch in.Tier {
	case TierPush, TierTurn, TierPull:
	case "":
		in.Tier = TierPull
	default:
		return fmt.Errorf("%w: bad tier %q", ErrInvalid, in.Tier)
	}
	// What a session says about itself only informs people, so anything this
	// version can't use is dropped rather than refused.
	switch in.State {
	case StateBusy, StateIdle, StateWaiting:
	default:
		in.State = ""
	}
	if len(in.Branch) > maxBranchBytes || strings.ContainsFunc(in.Branch, unicode.IsControl) {
		in.Branch = ""
	}
	now := b.now().UTC()
	s := Session{ID: id, Agent: agent, Name: in.Name, Cwd: in.Cwd, Branch: in.Branch, Tier: in.Tier, State: in.State, ActiveAt: in.ActiveAt, LastSeen: now, Follows: in.Follows}
	if s.ActiveAt.IsZero() || s.ActiveAt.After(now) {
		s.ActiveAt = now
	}
	var liveSince time.Time
	if in.IfRunning {
		if in.Replaces == "" || in.Replaces == id {
			return fmt.Errorf("%w: if_running only goes with replaces, naming another session", ErrInvalid)
		}
		liveSince = now.Add(-SessionTTL)
	} else if err := b.store.UpsertSession(ctx, s); err != nil {
		return err
	}
	if in.Replaces != "" && in.Replaces != id {
		if err := b.store.MoveSession(ctx, agent, in.Replaces, id, liveSince); errors.Is(err, ErrNotFound) {
			return &AddressError{Code: RecipientSessionEnded, Msg: fmt.Sprintf("%s's session %s isn't running, so nothing was moved to it", agent, id), kind: ErrNotFound}
		} else if err != nil {
			return err
		}
		if err := b.store.EndSession(ctx, agent, in.Replaces, now); err != nil {
			return err
		}
		b.emit(Event{Kind: "session", Type: "ended", Agent: agent, Session: in.Replaces})
	}
	b.notify(agent)
	b.emit(Event{Kind: "session", Type: "reported", Agent: agent, Session: id, Name: s.Name, State: s.State})
	b.tellRefused(ctx, agent, id)
	return nil
}

// EndSession records that a session closed, so new conversations go to the
// default session without delay. Messages pinned to it wait for it to come
// back; see claimFilter.
func (b *Bus) EndSession(ctx context.Context, agent, id string) error {
	now := b.now().UTC()
	if err := b.store.EndSession(ctx, agent, id, now); err != nil {
		return err
	}
	b.notify(agent)
	b.emit(Event{Kind: "session", Type: "ended", Agent: agent, Session: id})
	// Tell whoever sent what it hadn't taken yet: it waits for the session to
	// come back, and isn't given to another one.
	b.noticeHeld(ctx, false)
	return nil
}

// DefaultUnpinnedGrace is several of wait_for_reply's thread checks.
const DefaultUnpinnedGrace = 2 * time.Minute

func (b *Bus) unpinnedBefore(now time.Time) time.Time {
	switch {
	case b.UnpinnedGrace < 0:
		return now
	case b.UnpinnedGrace > 0:
		return now.Add(-b.UnpinnedGrace)
	}
	return now.Add(-DefaultUnpinnedGrace)
}

func (b *Bus) holdFor() time.Duration {
	if b.HoldFor > 0 {
		return b.HoldFor
	}
	return DefaultHoldFor
}

// days says d in whole days when it is some, else as Go writes it.
func days(d time.Duration) string {
	if d >= 24*time.Hour && d%(24*time.Hour) == 0 {
		n := int(d / (24 * time.Hour))
		if n == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", n)
	}
	return d.String()
}

// listening is since when the bus has listened (it started or the machine
// woke), and when it last heard from any session before that: zero if never.
// Both are taken together, before sessions report again and overwrite their
// last_seen, and read together.
type listening struct{ since, heard time.Time }

// woke starts listening again after a sleep: sessions were last heard
// before it, up to last, when the bus last ran.
func (b *Bus) woke(last, now time.Time) {
	b.listening.Store(&listening{since: now, heard: last})
	b.lastExpire = time.Time{}
}

// quiet reports whether the bus has listened for too short a time, since it
// started or the machine woke, to tell that a session it hasn't heard from
// has stopped.
func (b *Bus) quiet(now time.Time) bool {
	return b.quietSince(b.listening.Load(), now)
}

func (b *Bus) quietSince(l *listening, now time.Time) bool {
	q := b.QuietFor
	if q == 0 {
		q = SessionTTL
	}
	return q > 0 && now.UnixMilli()-l.since.UnixMilli() < q.Milliseconds()
}

// stoppedBefore is when a session must have stopped by for the senders of its
// held mail to hear of it, so that a restart worries nobody.
func (b *Bus) stoppedBefore(now time.Time) time.Time {
	switch {
	case b.HeldGrace < 0:
		return time.Time{}
	case b.HeldGrace > 0:
		return b.awakeSince(now.Add(-b.HeldGrace))
	}
	return b.awakeSince(now.Add(-RestartGrace))
}

// noticeHeld tells the senders of messages held for a session that isn't
// running, once each, that they are held. It also takes back what such a
// session was told of refused letters and never read. Only the sweep, which notices a
// wake before it looks, passes lapsed: then sessions that went silent count
// too, not only those that closed.
func (b *Bus) noticeHeld(ctx context.Context, lapsed bool) {
	now := time.Now()
	lapsed = lapsed && !b.quiet(now)
	b.settleHeld(ctx, HoldQuery{Lapsed: lapsed, LiveSince: now.Add(-SessionTTL), UnpinnedBefore: b.unpinnedBefore(now), StoppedBefore: b.stoppedBefore(now), Now: now, Limit: inboxBatch})
	now = b.now()
	liveSince := time.UnixMilli(0)
	if lapsed {
		liveSince = now.Add(-SessionTTL)
	}
	if err := b.store.SettleRefused(ctx, now, liveSince); err != nil && ctx.Err() == nil {
		b.log.Error("settle notices of refused letters", "err", err)
	}
}

// expireHeld expires messages held longer than HoldFor for a session that
// isn't running, and tells their senders. It also forgets old refusals.
func (b *Bus) expireHeld(ctx context.Context) {
	now := time.Now()
	if b.quiet(now) {
		return
	}
	b.settleHeld(ctx, HoldQuery{Expire: true, Lapsed: true, LiveSince: now.Add(-SessionTTL), UnpinnedBefore: b.unpinnedBefore(now), Before: now.Add(-b.holdFor()), Now: now, Limit: inboxBatch})
	now = b.now()
	if err := b.store.ForgetRefusals(ctx, now.Add(-SessionKeep), now); err != nil && ctx.Err() == nil {
		b.log.Error("forget old refusals", "err", err)
	}
}

func (b *Bus) settleHeld(ctx context.Context, q HoldQuery) {
	agents := map[string]Agent{}
	if list, err := b.store.ListAgents(ctx); err == nil {
		for _, a := range list {
			agents[a.Name] = a
			if q.Lapsed && a.Delivery == DeliveryPull && !PicksSession(a) {
				live, err := b.store.LiveSessions(ctx, a.Name, q.LiveSince)
				if err != nil {
					// Leave the agent out: its mail stays as it is until a
					// later sweep can tell.
					b.log.Error("find default for held messages", "agent", a.Name, "err", err)
					continue
				}
				if defaultSession(live, a) == nil {
					q.Unrouted = append(q.Unrouted, a.Name)
				}
			}
		}
	}
	var holders []Role
	if !q.Expire {
		holders = b.noticeHolders(ctx)
	}
	for {
		held, notices, err := b.store.SettleHeld(ctx, q, func(held []HeldMessage) []Message {
			return heldNotices(held, q.Expire, agents, holders, b.holdFor(), q.Now)
		})
		if err != nil {
			if ctx.Err() == nil {
				b.log.Error("settle held messages", "expire", q.Expire, "err", err)
			}
			return
		}
		if q.Expire {
			for _, m := range held {
				b.emitMessage(StatusExpired, m.Message, "", "")
			}
		}
		for _, n := range notices {
			b.emitMessage(StatusQueued, n, "", "")
			b.notify(n.To)
		}
		if len(notices) > 0 {
			select {
			case b.kick <- struct{}{}:
			default:
			}
		}
		if len(held) < q.Limit {
			return
		}
	}
}

// plural is one for a single message, else many.
func plural(n int, one, many string) string {
	if n > 1 {
		return many
	}
	return one
}

// heldNotices tells each sender about its messages in held, one notice per
// thread and pair of sessions, naming every message.
func heldNotices(held []HeldMessage, expired bool, agents map[string]Agent, holders []Role, hold time.Duration, now time.Time) []Message {
	type key struct{ thread, from, fromSession, to, toSession string }
	var order []key
	groups := map[key][]HeldMessage{}
	for _, h := range held {
		k := key{h.ThreadID, h.From, h.FromSession, h.To, h.ToSession}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], h)
	}
	kind := "held"
	if expired {
		kind = "expired"
	}
	var out []Message
	for _, k := range order {
		g := groups[k]
		ids := make([]string, len(g))
		for i, h := range g {
			ids[i] = h.ID
		}
		to, ok := agents[k.to]
		if !ok {
			to = Agent{Name: k.to}
		}
		label := to.DisplayName() + " · " + k.toSession
		if g[0].SessionName != "" {
			label = to.DisplayName() + " · " + g[0].SessionName
		}
		subject := plural(len(ids), "your message ", "your messages ") + strings.Join(ids, ", ")
		verb := plural(len(ids), "is", "are")
		var text string
		if k.toSession == "" {
			if expired {
				text = fmt.Sprintf("%s: %s to %s expired. No session could take %s within %s of being held, so %s never delivered. Choose a default with birdie session default or turn fallback on, then send a new message; or send to a running session's address (list_agents shows them).",
					SessionRequired, subject, to.DisplayName(), plural(len(ids), "it", "them"), days(hold), plural(len(ids), "it was", "they were"))
			} else {
				text = fmt.Sprintf("%s: %s to %s %s held because no default session is running and fallback is off. Choose a default with birdie session default or turn fallback on so a running session can take %s. If none does within %s from now, %s and you'll be told. To reach a session directly, send a new message to its address (list_agents shows them).",
					SessionRequired, subject, to.DisplayName(), verb, plural(len(ids), "it", "them"), days(hold), plural(len(ids), "it expires", "they expire"))
			}
		} else if expired {
			text = fmt.Sprintf("%s: %s to %s expired. That session stopped and didn't come back within %s, so %s never delivered, and no other session got %s. To reach a session that is running, send a new message to its address (list_agents shows them).",
				RecipientSessionEnded, subject, label, days(hold), plural(len(ids), "it was", "they were"), plural(len(ids), "it", "them"))
		} else {
			since := ""
			if at := g[0].StoppedAt; !at.IsZero() {
				format := "15:04"
				if now.Sub(at) >= 12*time.Hour {
					format = "Jan 2 15:04"
				}
				since = " since " + at.Local().Format(format)
			}
			text = fmt.Sprintf(HeldNotice+"%s to %s %s for that session, which has been away%s (%s). %s when it comes back, and no other session gets %s. If it stays away for %s, %s and you'll be told. To reach a running session, send a new message to its address (list_agents shows them).",
				subject, label, plural(len(ids), "waits", "wait"), since, RecipientSessionEnded, plural(len(ids), "It goes there", "They go there"), plural(len(ids), "it", "them"), days(hold), plural(len(ids), "it expires", "they expire"))
		}
		if slices.ContainsFunc(g, func(h HeldMessage) bool { return h.Pressing }) {
			text += elsewhere(holders, Writer{k.from, k.fromSession}, Writer{k.to, k.toSession})
		}
		out = append(out, Message{
			ID:        "msg_" + randHex(12),
			ThreadID:  k.thread,
			InReplyTo: ids[0],
			From:      SystemSender,
			To:        k.from,
			ToSession: k.fromSession,
			Content:   text,
			Meta:      map[string]string{noticeKey: kind, "messages": strings.Join(ids, ",")},
			Status:    StatusQueued,
			CreatedAt: now.UTC(),
		})
	}
	return out
}

// Send queues a message from the authenticated agent from. Replies inherit
// the parent's thread (and its other participant when To is empty), and only
// participants may post into an existing thread.
func (b *Bus) Send(ctx context.Context, from string, in SendInput) (Message, error) {
	switch in.Priority {
	case "", "p0", "p1", "p3":
	default:
		return Message{}, fmt.Errorf("%w: priority must be p0, p1 or p3", ErrInvalid)
	}
	if strings.TrimSpace(in.Content) == "" {
		return Message{}, fmt.Errorf("%w: content is required", ErrInvalid)
	}
	var now, proceed time.Time
	if in.ProceedAt != "" {
		now = b.now()
		var err error
		proceed, err = time.Parse(time.RFC3339, in.ProceedAt)
		if err != nil {
			proceed, err = nextClock(in.ProceedAt, now, 24*time.Hour)
		}
		if err != nil || !proceed.After(now) || proceed.After(now.Add(MaxProceed)) {
			return Message{}, fmt.Errorf("%w: proceed_at must be a local HH:MM or an RFC3339 time, in the future and at most 7 days away", ErrInvalid)
		}
		if len(in.Content) > MaxDigestBytes {
			return Message{}, fmt.Errorf("%w: a message with proceed_at must be under 64 KB", ErrInvalid)
		}
	}

	thread := in.ThreadID
	joins := in.InReplyTo != "" // it answers, or follows up in, a conversation that exists
	var pinned string           // the session the thread says should get this
	var parent Message
	if in.InReplyTo != "" {
		var err error
		parent, err = b.store.GetMessage(ctx, in.InReplyTo)
		if errors.Is(err, ErrNotFound) {
			return Message{}, fmt.Errorf("%w: unknown message %q", ErrNotFound, in.InReplyTo)
		} else if err != nil {
			return Message{}, err
		}
		if parent.From != from && parent.To != from {
			return Message{}, fmt.Errorf("%w: not a participant in message %q", ErrForbidden, in.InReplyTo)
		}
		if thread != "" && thread != parent.ThreadID {
			return Message{}, fmt.Errorf("%w: thread_id does not match in_reply_to", ErrInvalid)
		}
		thread = parent.ThreadID
		if in.To == "" {
			in.To = parent.From
			if parent.From == from {
				in.To = parent.To
			}
		}
		// An answer goes back to the session that asked.
		if in.To == parent.From {
			pinned = parent.FromSession
		} else if in.To == parent.To {
			pinned = parent.ToSession
		}
	} else if thread != "" {
		exists, member, err := b.store.ThreadAccess(ctx, thread, from)
		if err != nil {
			return Message{}, err
		}
		if exists && !member {
			return Message{}, fmt.Errorf("%w: not a participant in thread %q", ErrForbidden, thread)
		}
		joins = exists
	}
	if in.To == "" {
		return Message{}, fmt.Errorf("%w: to is required unless in_reply_to is set", ErrInvalid)
	}
	if IsSystemSender(in.To) {
		return Message{}, fmt.Errorf("%w: %s notices can't be answered", ErrInvalid, SystemSender)
	}
	addr, err := ParseAddress(in.To)
	if err != nil {
		return Message{}, err
	}
	if addr.Node != "" {
		return Message{}, fmt.Errorf("%w: can't reach %q: birdie only connects agents on this machine for now", ErrInvalid, in.To)
	}
	to, err := b.store.GetAgent(ctx, addr.Agent)
	if errors.Is(err, ErrNotFound) {
		return Message{}, fmt.Errorf("%w: unknown agent %q", ErrNotFound, addr.Agent)
	} else if err != nil {
		return Message{}, err
	}
	toSession := pinned
	var overridden string
	var others []SessionRef // running sessions with the name that were passed over
	name := addr.Session
	if addr.Session != "" {
		s, more, err := b.findSession(ctx, to, addr)
		if err != nil {
			return Message{}, b.keepOutline(ctx, from, in, to, strings.TrimPrefix(addr.String(), to.Name+"/"), err)
		}
		if in.InReplyTo != "" && from != to.Name && to.Name == parent.From &&
			parent.FromSession != "" && parent.FromSession != s.ID && b.running(ctx, to.Name, parent.FromSession) {
			toSession, overridden = parent.FromSession, s.ID
		} else {
			toSession, others = s.ID, more
		}
	} else if in.InReplyTo == "" && thread != "" {
		// A follow-up in a thread goes where an answer would.
		if toSession, err = b.store.ThreadSession(ctx, thread, from, to.Name); err != nil {
			return Message{}, err
		}
	}
	// A new conversation must name a session. One that answers or follows
	// up a conversation the recipient is in, with no session of it there
	// (asked by `birdie send`, or by an agent with no sessions), waits for
	// whoever waits on its thread or reads without being a session; no
	// session is picked for it.
	if joins {
		if _, member, err := b.store.ThreadAccess(ctx, thread, to.Name); err != nil {
			return Message{}, err
		} else if !member {
			joins = false
		}
	}
	if toSession == "" && !joins && to.Delivery == DeliveryPull && !PicksSession(to) {
		s, more, err := b.chosenSession(ctx, to)
		if err != nil {
			return Message{}, b.keepOutline(ctx, from, in, to, "", err)
		}
		toSession, others, name = s.ID, more, s.Name
	}
	if err := b.admit(ctx, from, to.Name, in.FromSession, toSession, in.Priority); err != nil {
		return Message{}, err
	}

	id := randHex(12)
	if thread == "" {
		thread = "thr_" + id
	}
	m := Message{
		ID:          "msg_" + id,
		ThreadID:    thread,
		InReplyTo:   in.InReplyTo,
		From:        from,
		To:          to.Name,
		FromSession: in.FromSession,
		ToSession:   toSession,
		Content:     in.Content,
		Priority:    in.Priority,
		Meta:        in.Meta,
		Status:      StatusQueued,
		CreatedAt:   b.now().UTC(),
	}
	var targetName string
	if m.ToSession != "" && (to.Delivery == DeliveryPull || m.Priority == "" || m.Priority == "p3") {
		// The settings of the session the mail lands on (pinned, in a thread, or routed to a chosen default):
		// unranked mail, and the reply lift for an explicit p3.
		session, stopped := b.sessionAtSend(ctx, to.Name, m.ToSession)
		targetName = session.Name
		// Stored with the message, so a notice can't also tell the sender.
		if stopped && to.Delivery == DeliveryPull {
			m.Held = RecipientSessionEnded
		}
	}
	unranked := to.UnrankedAs(targetName)
	kindNote := b.recordKind(ctx, &m, in, parent.From == m.To || joins)
	if !proceed.IsZero() {
		if m.Meta == nil {
			m.Meta = make(map[string]string)
		}
		m.Meta["proceed_at"] = proceed.UTC().Format(time.RFC3339)
	}
	formNote, raised, err := b.saveSend(ctx, &m, parent, unranked, to.ReplyLift(targetName), in.KindAware)
	if err != nil {
		return Message{}, err
	}
	var due time.Time
	m.Note, m.Cost, due = b.deliveryNote(ctx, to, m, b.sessionLabel)
	if !proceed.IsZero() {
		switch left := proceed.Sub(now); {
		case left < MinNotice:
			m.Note += "; your deadline is under 10 minutes away, so silence can't count: move the deadline"
		case !due.IsZero() && due.After(proceed.Add(-MinNotice)):
			advice := "send p1 or move the deadline"
			if strings.Contains(m.Note, inboxHoldNote) {
				advice = "move the deadline"
			}
			m.Note += fmt.Sprintf("; held until about %s, after your deadline (it must arrive 10 minutes before): %s", due.Local().Format("15:04"), advice)
		}
		if m.Cost == "waits" {
			m.Note += "; it waits for the recipient to open a session, which may be after your deadline: move the deadline"
		} else if due.IsZero() && m.Cost == "held" && proceed.Sub(now) < time.Hour {
			m.Note += "; it may arrive after your deadline: move it or send p1"
		}
	}
	if raised != "" && !m.Defaulted {
		m.Note = "raised from p3 to p1 because " + raised + "; " + m.Note
	}
	if m.Defaulted {
		setting := unranked + " by the recipient's setting for unranked mail"
		if m.Priority != unranked {
			setting += ", raised to " + m.Priority + " for a reply to its own message or a question"
		}
		m.Note = setting + "; " + m.Note
	}
	if len(others) > 0 {
		m.OtherSessions = others
		m.Note += "; " + othersNote(to, name, others)
	}
	if overridden != "" {
		asker := b.sessionLabel(ctx, to, toSession)
		named := b.sessionLabel(ctx, to, overridden)
		if asker == named {
			// Two sessions can share a name; the ids tell them apart.
			asker, named = asker+" "+toSession, named+" "+overridden
		}
		m.Note += fmt.Sprintf(". This answer goes to the session that asked (%s), not %s. To reach %s instead, send with thread_id and no in_reply_to.", asker, named, named)
	}
	if kindNote != "" {
		m.Note += "\n" + kindNote
	}
	if formNote != "" {
		m.Note += "\n" + formNote
	}
	if unread := b.unreadNote(ctx, to, m, joins); unread != "" {
		m.Note, m.Cost = unread+m.Note, "waits"
	}
	if to.Delivery == DeliveryPull {
		b.notify(to.Name)
	} else {
		if _, ok := b.deliverers[to.Delivery]; !ok {
			b.log.Warn("no deliverer registered; message stays queued", "kind", to.Delivery, "to", to.Name)
		}
		select {
		case b.kick <- struct{}{}:
		default:
		}
	}
	return m, nil
}

// Serialize the first-reply check with the insert and the existing replied mark.
// It returns the decision form's note and why m was raised from p3, if it was.
func (b *Bus) saveSend(ctx context.Context, m *Message, parent Message, unranked, replyLift string, kindAware bool) (formNote, raised string, err error) {
	if parent.ID != "" {
		b.replyMu.Lock()
		defer b.replyMu.Unlock()
	}
	// The web app sends as "me". Personal messages and notices stay unranked.
	if m.Priority == "" && m.From != "me" && !IsSystemSender(m.From) && (unranked == "p1" || unranked == "p3") {
		m.Priority, m.Defaulted = unranked, true
	}
	if replyLift != "off" && m.Priority == "p3" {
		liftReply := false
		if parent.ID != "" && parent.From == m.To && m.ToSession != "" && parent.FromSession == m.ToSession {
			liftReply = m.Defaulted
			if !liftReply && (replyLift == "all" || !askedNothing(parent)) {
				current, err := b.store.GetMessage(ctx, parent.ID)
				if err != nil {
					return "", "", err
				}
				liftReply = current.Status != StatusReplied
			}
		}
		if liftReply {
			raised = "it is the first answer to a message of that session"
			if parent.Meta["kind"] == "question" {
				raised = "it is the first answer to a question of that session"
			}
		} else if AsksQuestions(*m) {
			raised = "it asks a question"
		}
		if raised != "" {
			m.Priority = "p1"
		}
	}
	// A question the sender declared has someone waiting on the answer, so it never waits in a digest.
	// A kind read from the first line is a guess and keeps the sender's priority.
	if m.Priority == "p3" && m.Meta["kind"] == "question" && m.Meta["kind_source"] != "prefix" {
		m.Priority, raised = "p1", "kind=question"
	}
	formNote, err = b.recordDecisionForm(ctx, m, kindAware)
	if err != nil {
		return "", "", err
	}
	if err := b.store.InsertMessage(ctx, *m); err != nil {
		return "", "", err
	}
	select {
	case b.decisionKick <- struct{}{}:
	default:
	}
	b.emitMessage(StatusQueued, *m, "", "")
	if parent.ID != "" {
		if changed, err := b.store.MarkReplied(ctx, parent.ID, m.From, m.FromSession, parent.From == parent.To); err != nil {
			b.log.Error("mark replied", "id", parent.ID, "err", err)
		} else if changed {
			b.emitMessage(StatusReplied, parent, "", "")
		}
	}
	return formNote, raised, nil
}

// Receive claims queued messages for agent, long-polling up to wait when the
// inbox is empty.
func (b *Bus) Receive(ctx context.Context, agent, threadID string, wait time.Duration) ([]Message, error) {
	return b.ReceiveFor(ctx, ReceiveInput{Agent: agent, Thread: threadID, Wait: wait})
}

// ReceiveFor is Receive with session scoping and leases.
func (b *Bus) ReceiveFor(ctx context.Context, in ReceiveInput) ([]Message, error) {
	switch in.At {
	case "", Midturn, Boundary, Turn:
	default:
		return nil, fmt.Errorf("%w: at must be midturn, boundary or turn", ErrInvalid)
	}
	deadline := time.Now().Add(min(in.Wait, MaxWait))
	for {
		// Subscribe before claiming so a send between the two isn't missed.
		ch := b.subscribe(in.Agent)
		// A push to a pull-only session waits, looking again now and then,
		// since the switch is flipped from another process.
		held := false
		var err error
		if in.Push && in.Session != "" {
			held, err = b.store.SessionPullOnly(ctx, in.Agent, in.Session)
		}
		var msgs []Message
		var settleIn time.Duration
		if err == nil && !held {
			now := b.now()
			var f ClaimFilter
			f, err = b.claimFilter(ctx, in, now)
			if err == nil {
				msgs, settleIn, err = b.store.ClaimInbox(ctx, f, now)
			}
		}
		if err != nil || len(msgs) > 0 {
			b.unsubscribe(in.Agent, ch)
			if err == nil {
				for _, m := range msgs {
					b.emitMessage(m.Status, m, in.Session, "")
				}
			}
			return msgs, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			b.unsubscribe(in.Agent, ch)
			return []Message{}, nil
		}
		if held {
			remaining = min(remaining, PullOnlyCheck)
		}
		if settleIn > 0 {
			remaining = min(remaining, settleIn)
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ch:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			b.unsubscribe(in.Agent, ch)
			return nil, ctx.Err()
		}
		timer.Stop()
		b.unsubscribe(in.Agent, ch)
	}
}

// PullOnly reports whether agent's session id is pull-only.
func (b *Bus) PullOnly(ctx context.Context, agent, id string) (bool, error) {
	return b.store.SessionPullOnly(ctx, agent, id)
}

// PullOnlyCheck is how often a waiting push delivery looks again at whether
// its session is still pull-only.
var PullOnlyCheck = 5 * time.Second

// SetPullOnly turns pull-only on or off for the running session at addr
// (agent/name, agent/id or agent/name#id). A pull-only session gets messages
// only when it checks (check_inbox, wait_for_reply); nothing is pushed into it.
func (b *Bus) SetPullOnly(ctx context.Context, addr string, on bool) (Session, error) {
	a, err := ParseAddress(addr)
	if err != nil {
		return Session{}, err
	}
	if a.Session == "" {
		return Session{}, fmt.Errorf("%w: %q names an agent, not one of its sessions (want agent/name, agent/id or agent/name#id)", ErrInvalid, addr)
	}
	agent, err := b.store.GetAgent(ctx, a.Agent)
	if err != nil {
		return Session{}, err
	}
	s, _, err := b.findSession(ctx, agent, a)
	if err != nil {
		return Session{}, err
	}
	if err := b.store.SetSessionPullOnly(ctx, agent.Name, s.ID, on); err != nil {
		return Session{}, err
	}
	// Read back, for the tier it now has.
	if s, _, err = b.findSession(ctx, agent, Address{Agent: agent.Name, Session: s.ID}); err != nil {
		return Session{}, err
	}
	s.Address = addressOf(agent, s)
	return s, nil
}

// Unread counts what the receiver would get from ReceiveFor right now.
func (b *Bus) Unread(ctx context.Context, in ReceiveInput) (int, error) {
	counts, err := b.UnreadCounts(ctx, in)
	return counts.Unread, err
}

type InboxCounts struct {
	Unread   int
	Urgent   int
	NewestP0 int64 // when the newest p0 was sent, in Unix milliseconds, or 0
}

// UnreadCounts also counts the ready mail within the same inbox: p0, p1 and unranked, which neither a digest
// nor a bundle holds.
func (b *Bus) UnreadCounts(ctx context.Context, in ReceiveInput) (InboxCounts, error) {
	now := b.now()
	f, err := b.claimFilter(ctx, in, now)
	if err != nil {
		return InboxCounts{}, err
	}
	f.RespectHold = in.Session != ""
	b.mu.Lock()
	if b.positions[[2]string{in.Agent, in.Session}].at == "" {
		f.Bundle = 0 // a client that doesn't say where its turn is gets its letters one by one
	}
	b.mu.Unlock()
	return b.store.CountInbox(ctx, f, now)
}

func (b *Bus) claimFilter(ctx context.Context, in ReceiveInput, now time.Time) (ClaimFilter, error) {
	f := ClaimFilter{Agent: in.Agent, Thread: in.Thread, Session: in.Session, At: in.At, LiveSince: now.Add(-SessionTTL), Limit: inboxBatch}
	f.DeadlineShown = in.DeadlineShown
	if in.At == Turn {
		f.Digest = DigestEvery
		if in.Digest > 0 {
			f.Digest = min(MaxDigest, max(MinDigest, in.Digest))
		}
	}
	if in.Lease > 0 {
		f.LeaseUntil = now.Add(max(in.Lease, time.Millisecond))
	}
	var a Agent
	var err error
	if f.Bundle, f.Leads, err = b.bundleOf(ctx, in.Agent, in.Session); err != nil {
		return f, err
	}
	if in.Triage && in.At != "" {
		a, err = b.store.GetAgent(ctx, in.Agent)
		if err != nil {
			return f, err
		}
		name := ""
		if in.Session != "" {
			sessions, err := b.store.RecentSessions(ctx, in.Agent, now.Add(-SessionKeep))
			if err != nil {
				return f, err
			}
			if i := slices.IndexFunc(sessions, func(s Session) bool { return s.ID == in.Session }); i >= 0 {
				name = sessions[i].Name
			}
		}
		f.Triage = a.TriageSetting(name) == "on"
		if f.Triage && in.At == Turn {
			f.OwnerAt, f.OwnerBusy = in.OwnerAt, in.OwnerBusy
		}
	}
	if in.Session == "" {
		// Not a session: it takes only mail that isn't for a running one
		// (see the store), and on a thread it named, mail for a session
		// that has gone.
		f.Orphans = in.Thread != ""
		return f, nil
	}
	// Waiting on a thread names what it wants, so it doesn't need to be the
	// default session, and it may collect an answer whose session has gone.
	if in.Thread != "" {
		f.Unpinned, f.Orphans = true, true
		return f, nil
	}
	// Otherwise only the default takes new conversations. It doesn't take
	// answers meant for a session that has gone: what they answer was said in
	// that session, so they wait for it to come back.
	if a.Name == "" {
		a, err = b.store.GetAgent(ctx, in.Agent)
		if err != nil {
			return f, err
		}
	}
	live, err := b.store.LiveSessions(ctx, in.Agent, f.LiveSince)
	if err != nil {
		return f, err
	}
	if in.Push {
		f.RespectHold = true
		for _, session := range live {
			if session.ID == in.Session {
				b.mu.Lock()
				key := [2]string{in.Agent, in.Session}
				if in.At == "" {
					delete(b.positions, key)
				} else {
					b.positions[key] = claimPosition{at: in.At, digest: f.Digest, triage: f.Triage,
						ownerAt: f.OwnerAt, ownerBusy: f.OwnerBusy}
				}
				b.mu.Unlock()
				break
			}
		}
	}
	d := defaultSession(live, a)
	f.Unpinned = d != nil && d.ID == in.Session
	return f, nil
}

// Ack confirms the agent got a claimed message.
func (b *Bus) Ack(ctx context.Context, agent, id string, lease ...int64) error {
	return b.settle(ctx, agent, id, true, lease)
}

// Nack returns a claimed message to the queue for another delivery attempt.
func (b *Bus) Nack(ctx context.Context, agent, id string, lease ...int64) error {
	return b.settle(ctx, agent, id, false, lease)
}

// AckUnanswered confirms a claimed message like Ack, for one that a turn showed
// and never answered, and tells its sender. The turn isn't run again: it may
// have acted already, and a message that asks for a restart would loop.
func (b *Bus) AckUnanswered(ctx context.Context, agent, id, reason string, lease ...int64) error {
	what, ok := unanswered[reason]
	if !ok {
		return fmt.Errorf("%w: unanswered must be cut_off, interrupted, stopped, blocked, failed, silent or cannot_reply", ErrInvalid)
	}
	var until int64
	if len(lease) > 0 {
		until = lease[0]
	}
	name := agent
	if a, err := b.store.GetAgent(ctx, agent); err == nil {
		name = a.DisplayName()
	}
	ended := reason == reasonSilent || reason == reasonCannotReply
	var owners []string
	if ended {
		raw, err := b.store.GetState(ctx, DecisionFormKey)
		owners = ReadDecisionFormConfig(raw, err, b.log).Owners
	}
	ids, notices, err := b.store.SettleTelling(ctx, id, agent, b.now(), until, reason == reasonSilent, func(settled []Message) []Message {
		var out []Message
		for _, m := range settled {
			if ended && !WantsAnswer(m, owners) {
				continue
			}
			// Nobody needs to send an ordinary fyi or status again, if its sender chose that kind.
			// An interruption without a known cause may be the recipient's own user, so for a p3 it
			// isn't worth a notice.
			if IsSystemSender(m.From) || (NeedsNoReply(m) && m.Meta["kind_source"] != "prefix") ||
				(reason == "interrupted" && m.Priority == "p3") || reason == "stopped" {
				continue
			}
			n := Message{
				ID:        "msg_" + randHex(12),
				ThreadID:  m.ThreadID,
				InReplyTo: m.ID,
				From:      SystemSender,
				To:        m.From,
				ToSession: m.FromSession,
				Content:   fmt.Sprintf("Your message %s reached %s, but %s, so it was probably not answered. It won't be shown again. If you still need an answer, check what is already done, then send it again.", m.ID, name, what),
				Meta:      map[string]string{noticeKey: noticeUnanswered, "messages": m.ID},
				Status:    StatusQueued,
				CreatedAt: b.now().UTC(),
			}
			if m.Priority == "p3" {
				n.Priority = "p3" // it can wait for a digest, as the message could
			}
			switch reason {
			case reasonSilent:
				n.Meta[noticeKey] = noticeSilent
				n.Content = fmt.Sprintf("Shown, not answered: your message %s was shown to %s, and the turn ended without an answer on its thread. One may still come. It won't be shown again; if you still need an answer later, send it again.", m.ID, name)
				if m.Meta["proceed_at"] != "" {
					n.Content += " At its deadline, go by its receipt in the thread."
				}
				n.Priority = "p3"
			case reasonCannotReply:
				n.Content = fmt.Sprintf("Shown, not answered: your message %s was shown to %s, which can't send an answer right now, for example because a plan is open there. Silence is not consent. It won't be shown again; if you still need an answer later, send it again.", m.ID, name)
				n.Priority = "p3"
			}
			out = append(out, n)
		}
		return out
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if m, err := b.store.GetMessage(ctx, id); err == nil {
			b.emitMessage(StatusDelivered, m, "", "")
		}
	}
	for _, n := range notices {
		b.emitMessage(StatusQueued, n, "", "")
		b.notify(n.To)
	}
	if len(notices) > 0 {
		select {
		case b.kick <- struct{}{}:
		default:
		}
	}
	return nil
}

// unanswered says what stopped the turn that showed a message.
var unanswered = map[string]string{
	"cut_off":     "its turn was cut off before it ended",
	"interrupted": "its turn was cut off before it ended", // Hermes didn't say by whom
	"blocked":     "a plugin there stopped the turn before it started",
	"failed":      "three turns failed on it",
	"stopped":     "", // by the recipient's own user: no notice, but silence isn't consent
	// The turn ended, and nothing answered the message.
	reasonSilent:      "",
	reasonCannotReply: "",
}

const (
	reasonSilent      = "silent"
	reasonCannotReply = "cannot_reply" // something there blocks sending, such as an open plan
)

// Renew extends a live claim and returns its new Unix millisecond deadline, or
// zero if the caller no longer holds that version of the claim.
func (b *Bus) Renew(ctx context.Context, agent, id string, current int64, seconds uint64) (int64, error) {
	if seconds == 0 {
		seconds = 120
	}
	// The conversion sits under the comparison, so code scanning sees the bound (it does not read min()).
	ttl := 600 * time.Second
	if seconds < 600 {
		ttl = time.Duration(seconds) * time.Second
	}
	now := b.now()
	until := now.Add(ttl).UnixMilli()
	renewed, err := b.store.Renew(ctx, id, agent, current, now.UnixMilli(), until)
	if err != nil || !renewed {
		return 0, err
	}
	return until, nil
}

func (b *Bus) settle(ctx context.Context, agent, id string, ok bool, lease []int64) error {
	var until int64
	if len(lease) > 0 {
		until = lease[0]
	}
	settled, err := b.store.Settle(ctx, id, agent, ok, b.now(), until)
	if err != nil || len(settled) == 0 {
		return err
	}
	if !ok {
		b.notify(agent)
		settled = []string{id}
	}
	for _, id := range settled {
		if m, err := b.store.GetMessage(ctx, id); err == nil {
			if ok {
				b.emitMessage(StatusDelivered, m, "", "")
			} else if m.ToSession != "" && !b.running(ctx, agent, m.ToSession) {
				// A /clear can end the conversation while it holds the claim.
				b.noticeHeld(ctx, false)
			}
		}
	}
	return nil
}

// Complete finishes a message a Deliverer accepted with ErrAccepted.
func (b *Bus) Complete(ctx context.Context, agent, id string) error {
	return b.Ack(ctx, agent, id)
}

// Notice tells the sender of m something went wrong with it. kind keeps it to
// one notice of that kind per thread.
func (b *Bus) Notice(ctx context.Context, m Message, kind, text string) error {
	if IsSystemSender(m.From) {
		return nil
	}
	if exists, err := b.store.HasNotice(ctx, m.ThreadID, m.From, kind); err == nil && exists {
		return nil
	}
	id := randHex(12)
	n := Message{
		ID:        "msg_" + id,
		ThreadID:  m.ThreadID,
		InReplyTo: m.ID,
		From:      SystemSender,
		To:        m.From,
		ToSession: m.FromSession,
		Content:   text,
		Meta:      map[string]string{noticeKey: kind},
		Status:    StatusQueued,
		CreatedAt: time.Now().UTC(),
	}
	if err := b.store.InsertMessage(ctx, n); err != nil {
		return err
	}
	b.emitMessage(StatusQueued, n, "", "")
	b.notify(m.From)
	select {
	case b.kick <- struct{}{}:
	default:
	}
	return nil
}

// admit decides whether from may message to right now. Rules about who may
// reach whom belong here, including any later ones for other machines.
func (b *Bus) admit(ctx context.Context, from, to, fromSession, toSession, priority string) error {
	limit := b.LoopLimit
	if limit == 0 {
		limit = DefaultLoopLimit
	}
	if limit < 0 {
		return nil
	}
	n, err := b.store.CountSent(ctx, from, to, fromSession, toSession, b.now().Add(-LoopWindow))
	if err != nil {
		return err
	}
	reached := n >= limit
	reason := "which looks like a loop"
	if priority == "p0" {
		// The same window counts all priorities. Divide the count so doubling
		// a very large configured limit cannot overflow.
		reached = n/2 >= limit
		reason = "which reaches the p0 limit and looks like a loop"
	}
	if reached {
		if fromSession != "" && toSession != "" {
			from = (Address{Agent: from, Session: fromSession}).String()
			to = (Address{Agent: to, Session: toSession}).String()
		}
		return fmt.Errorf("%w: %s has sent %s %d messages in the last %v, %s; check with your user before continuing",
			ErrLoop, from, to, n, LoopWindow, reason)
	}
	return nil
}

// sessionAtSend looks up a pinned session and reports whether it has stopped.
// After the initial listening window, a silent or unknown session counts as stopped.
func (b *Bus) sessionAtSend(ctx context.Context, agent, id string) (Session, bool) {
	now := b.now()
	recent, err := b.store.RecentSessions(ctx, agent, now.Add(-SessionKeep))
	if err != nil {
		return Session{}, false // don't claim it stopped when it can't be told
	}
	for _, s := range recent {
		if s.ID == id {
			return s, !s.EndedAt.IsZero() || (!s.Live(now) && !b.quiet(now))
		}
	}
	return Session{}, !b.quiet(now)
}

// running reports whether agent's session id is running.
func (b *Bus) running(ctx context.Context, agent, id string) bool {
	live, err := b.store.LiveSessions(ctx, agent, b.now().Add(-SessionTTL))
	if err != nil {
		return true // don't claim it closed when it can't be told
	}
	for _, s := range live {
		if s.ID == id {
			return true
		}
	}
	return false
}

const inboxHoldNote = " holds its inbox until "

// deliveryNote tells the sender when the recipient will see m and what it costs.
func (b *Bus) deliveryNote(ctx context.Context, to Agent, m Message, labelSession func(context.Context, Agent, string) string) (note, cost string, due time.Time) {
	switch to.Delivery {
	case DeliveryPull:
	case "webhook":
		return fmt.Sprintf("queued: being sent to %s's webhook; it answers in its own time", to.DisplayName()), "", due
	case "acp":
		return fmt.Sprintf("queued: birdie will start %s for this and post its answer on this thread", to.DisplayName()), "", due
	default:
		return "queued", "", due
	}
	live, err := b.Sessions(ctx, to)
	if err != nil {
		return "queued", "", due
	}
	var target *Session
	for i := range live {
		if (m.ToSession != "" && live[i].ID == m.ToSession) || (m.ToSession == "" && live[i].Default) {
			target = &live[i]
		}
	}
	if target == nil {
		if m.ToSession != "" {
			return fmt.Sprintf("queued: %s has no birdie right now (it is no longer open, or runs without it), so this waits for that session to come back, for up to %s; other sessions don't get it unless one waits on this thread. To reach a %s session that is open now, send a new message to its address (list_agents shows them)",
				labelSession(ctx, to, m.ToSession), days(b.holdFor()), to.DisplayName()), "waits", due
		}
		if len(live) > 0 {
			return fmt.Sprintf("queued, but no open session gets this by itself: it names none of %s's sessions. If it answers a message, that came from a session without birdie or from the command line. It waits for a wait_for_reply on this thread, or a check from the command line. To reach an open session, send to its address (list_agents shows them)", to.DisplayName()), "waits", due
		}
		return fmt.Sprintf("queued: %s has no open session; it gets this when it next checks or starts", to.DisplayName()), "waits", due
	}
	name := to.DisplayName()
	if target.Name != "" {
		name += " · " + target.Name
	}
	now := b.now()
	anchor := m.CreatedAt
	if anchor.IsZero() {
		anchor = now
	}
	if m.Priority != "p3" && target.cacheWarm(now) {
		cost = "warm"
	}
	switch target.Tier {
	case TierPush:
		if target.HoldUntil.After(now) && !PassesHold(m) {
			return fmt.Sprintf("held: %s"+inboxHoldNote+"%s; p0 goes through", name, target.HoldUntil.Local().Format("15:04")), "held", target.HoldUntil
		}
		b.mu.Lock()
		position := b.positions[[2]string{to.Name, target.ID}]
		b.mu.Unlock()
		at := position.at
		if cost == "" && m.Priority != "p3" && at != Midturn {
			cost = "wakes_cold"
		}
		bundle, leads, err := b.bundleOf(ctx, to.Name, target.ID)
		if err != nil {
			return "queued", "", due
		}
		f := ClaimFilter{Agent: to.Name, Session: target.ID, Unpinned: target.Default, At: at, RespectHold: true, Bundle: bundle, Leads: leads,
			Digest: position.digest, Triage: position.triage, OwnerAt: position.ownerAt, OwnerBusy: position.ownerBusy}
		if at != "" && (m.Priority == "p3" || (at == Midturn && m.Priority == "p1")) {
			open, _, err := b.store.InboxAllowsHeld(ctx, f, m.ID, now)
			if err != nil {
				return "queued", "", due
			}
			if open {
				if at == Boundary && target.ActiveAt.UnixMilli() <= now.Add(-CacheIdle).UnixMilli() {
					return "goes now; it has been idle over 50 minutes, so this starts its next turn", "wakes_cold", due
				}
				if target.cacheWarm(now) {
					cost = "warm"
				} else if at != Midturn {
					cost = "wakes_cold"
				}
				return "goes now; it can go with the next batch", cost, due
			}
		}
		if bundle > 0 && at != "" && (m.Priority == "p1" || m.Priority == "" || (m.Priority == "p3" && at != Midturn)) {
			if at == Midturn {
				f.At = Boundary // where it goes once the turn has ended
			}
			_, until, err := b.store.InboxAllowsHeld(ctx, f, m.ID, now)
			if err != nil {
				return "queued", "", due
			}
			digest := DigestEvery
			if at == Turn {
				digest = position.digest
			}
			// A p3 goes with the bundle or in its digest, whichever comes first.
			if !until.IsZero() && (m.Priority != "p3" || until.Before(anchor.Add(digest))) {
				until = until.Add(time.Minute - time.Millisecond).Truncate(time.Minute) // never a minute too early
				if at == Midturn {
					return fmt.Sprintf("held: %s takes its letters together, when its turn ends but not before about %s, or during a long turn after about 40 minutes; p0 goes through", name, until.Local().Format("15:04")), "held", due
				}
				return fmt.Sprintf("held: %s takes its letters together, about %s; p0 goes through; if it is in a turn then, it sees them when that ends", name, until.Local().Format("15:04")), "held", until
			}
		}
		if at == Turn {
			switch m.Priority {
			case "p0":
				return "goes now; it starts its next turn", cost, due
			case "p1":
				return "goes now; it sees this when its current turn ends, or at once if it is idle", cost, due
			case "p3":
				if target.ActiveAt.UnixMilli() >= now.Add(-(CacheIdle - position.digest)).UnixMilli() {
					due = anchor.Add(position.digest)
					at := due.Local().Format("15:04")
					if position.triage {
						due = anchor.Add(MaxDigest)
						return fmt.Sprintf("held until digest, about %s, or by %s if its owner is mid-conversation", at, due.Local().Format("15:04")), "held", due
					}
					return fmt.Sprintf("held until digest, about %s", at), "held", due
				}
				due = anchor.Add(IdleRelease)
				return fmt.Sprintf("held: goes in its next digest (one every %.4g minutes) while it is active, otherwise within an hour", position.digest.Minutes()), "held", due
			}
		} else if at != "" {
			switch {
			case m.Priority == "p0":
				return "p0: offered after a short batching window; its host may hold peer messages for its user first", cost, due
			case at == Midturn && (m.Priority == "p1" || (m.Priority == "" && bundle > 0)):
				return "held: sees this when its turn ends, or during a long turn after about 40 minutes", "held", due
			case m.Priority == "p3":
				due = anchor.Add(DigestEvery)
				return fmt.Sprintf("held until digest, about %s (by %s in a long turn)", due.Local().Format("15:04"), anchor.Add(Valve).Local().Format("15:04")), "held", due
			}
		}
		return fmt.Sprintf("queued: %s gets this right away", name), cost, due
	case TierTurn:
		return fmt.Sprintf("queued: %s sees this at its next tool call or end of turn; if it's idle, it waits for its user", name), cost, due
	}
	return fmt.Sprintf("queued: %s only sees this when it checks its inbox", name), cost, due
}

// sessionLabel names one of to's sessions as people see it: by its name if
// birdie still knows it, else by its id.
func (b *Bus) sessionLabel(ctx context.Context, to Agent, id string) string {
	return formatSessionLabel(to, id, b.recentLabelSessions(ctx, to))
}

func (b *Bus) recentLabelSessions(ctx context.Context, to Agent) []Session {
	recent, err := b.store.RecentSessions(ctx, to.Name, time.Now().Add(-SessionRetention))
	if err != nil {
		return nil
	}
	return recent
}

func formatSessionLabel(to Agent, id string, recent []Session) string {
	label := to.DisplayName() + " · " + id
	for _, s := range recent {
		if s.ID == id && s.Name != "" {
			label = to.DisplayName() + " · " + s.Name
		}
	}
	return label
}

func (b *Bus) Thread(ctx context.Context, threadID, agent string) ([]Message, error) {
	msgs, err := b.store.Thread(ctx, threadID, agent)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("%w: thread %q", ErrNotFound, threadID)
	}
	return msgs, nil
}

func (b *Bus) subscribe(agent string) chan struct{} {
	ch := make(chan struct{}, 1)
	b.mu.Lock()
	if b.waiters[agent] == nil {
		b.waiters[agent] = make(map[chan struct{}]struct{})
	}
	b.waiters[agent][ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *Bus) unsubscribe(agent string, ch chan struct{}) {
	b.mu.Lock()
	delete(b.waiters[agent], ch)
	if len(b.waiters[agent]) == 0 {
		delete(b.waiters, agent)
	}
	b.mu.Unlock()
}

func (b *Bus) notify(agent string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.waiters[agent] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// RunDelivery pushes queued messages to non-pull agents until ctx ends,
// retrying failures with exponential backoff.
func (b *Bus) RunDelivery(ctx context.Context) {
	if err := b.store.ReleaseOutbound(ctx); err != nil {
		b.log.Error("release unfinished deliveries", "err", err)
	}
	t := time.NewTicker(sweepInterval)
	defer t.Stop()
	// After a sleep, sessions may not have reported since, so the bus listens
	// again before taking silence as stopping.
	last := time.Now()
	awake := func(waiting bool) {
		now := time.Now()
		if asleep(time.Duration(now.UnixMilli()-last.UnixMilli())*time.Millisecond, now.Sub(last), waiting) {
			b.woke(last, now)
		}
		last = now
	}
	for {
		b.deliverDue(ctx)
		awake(false)
		if now := time.Now(); !b.quiet(now) && now.Sub(b.lastExpire) >= expireEvery {
			b.lastExpire = now
			// Expiring first spares a message that is already too old a
			// notice that it is held.
			b.expireHeld(ctx)
			b.noticeHeld(ctx, true)
			if err := b.tellClosed(ctx); err != nil && ctx.Err() == nil {
				b.log.Error("tell about closed sessions", "err", err)
			}
			if err := b.tellUnread(ctx); err != nil && ctx.Err() == nil {
				b.log.Error("tell about unread letters", "err", err)
			}
		}
		last = time.Now()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-b.kick:
		}
		awake(true)
	}
}

// asleep reports whether the machine slept, or the bus was stopped, during a
// stretch that took wall on the wall clock and mono on the monotonic clock.
// The monotonic clock stops while the machine sleeps (on macOS and Linux) and
// the wall clock doesn't. Delivering can be slow, so only that difference
// counts; waiting for the next tick never takes long, so any long wait does.
func asleep(wall, mono time.Duration, waiting bool) bool {
	return wall-mono > SessionBeat || (waiting && wall > SessionBeat)
}

func (b *Bus) deliverDue(ctx context.Context) {
	due, err := b.store.DueOutbound(ctx, time.Now(), inboxBatch)
	if err != nil {
		if ctx.Err() == nil {
			b.log.Error("load outbound", "err", err)
		}
		return
	}
	for _, o := range due {
		err := fmt.Errorf("no deliverer for kind %q", o.Agent.Delivery)
		if d, ok := b.deliverers[o.Agent.Delivery]; ok {
			dctx, cancel := context.WithTimeout(ctx, deliverTimeout)
			err = d.Deliver(dctx, o.Agent, o.Message)
			cancel()
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrAccepted) {
			if err := b.store.MarkClaimed(ctx, o.Message.ID); err != nil {
				b.log.Error("mark claimed", "id", o.Message.ID, "err", err)
			} else {
				b.emitMessage(StatusClaimed, o.Message, "", "")
			}
			continue
		}
		if err == nil {
			if err := b.store.MarkDelivered(ctx, o.Message.ID, time.Now()); err != nil {
				b.log.Error("mark delivered", "id", o.Message.ID, "err", err)
			} else {
				b.emitMessage(StatusDelivered, o.Message, "", "")
			}
			continue
		}
		attempts := o.Message.Attempts + 1
		failed := attempts >= maxAttempts
		next := time.Now().Add(min(time.Duration(1<<attempts)*time.Second, 5*time.Minute))
		b.log.Warn("delivery failed", "id", o.Message.ID, "to", o.Agent.Name, "attempt", attempts, "gave_up", failed, "err", err)
		why := err.Error()
		if err := b.store.RecordFailure(ctx, o.Message.ID, why, next, failed); err != nil {
			b.log.Error("record failure", "id", o.Message.ID, "err", err)
		} else if failed {
			b.emitMessage(StatusFailed, o.Message, "", why)
		} else {
			b.emitMessage("retrying", o.Message, "", why)
		}
		if failed {
			text := fmt.Sprintf("Your message %s to %s could not be delivered after %d attempts: %v", o.Message.ID, o.Agent.Name, attempts, err)
			if err := b.Notice(ctx, o.Message, "delivery_failed", text); err != nil {
				b.log.Error("send notice", "id", o.Message.ID, "err", err)
			}
		}
	}
}
