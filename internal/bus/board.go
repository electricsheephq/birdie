package bus

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The board holds jobs: a short card, short posts and decisions. It never
// starts, assigns or closes a job by itself. A post that tags a role becomes
// an ordinary message to whoever holds that role, through Bus.Send.

const (
	JobReady   = "ready"
	JobRunning = "running"
	JobWaiting = "waiting"
	JobDone    = "done"
	JobDropped = "dropped"

	// LinkResult is the kind of link a job needs before it can be done.
	LinkResult = "result"

	maxTitle    = 100
	maxDoneWhen = 300
	maxStands   = 500
	maxNext     = 200
	maxWaitsFor = 150
	maxWaits    = 10
	maxTarget   = 200
	maxLinks    = 10
	maxLinkText = 500
	maxPost     = 500
	maxTags     = 5
	maxMessage  = 4000 // a message recorded as a decision

	// BoardRingKey marks a message as a ring. It carries a card's title and
	// post, which others may have written, so no decision can be quoted from it.
	BoardRingKey = "board_ring"

	boardLines  = 30 // jobs in one answer
	latestPosts = 10 // posts on a card, unless all are asked for
	searchHits  = 3  // matches shown for one job
)

var jobStates = []string{JobReady, JobRunning, JobWaiting, JobDone, JobDropped}

// Role is a name others can tag, bound to one agent and one of its sessions.
// Session is empty for an agent that has none (ACP).
type Role struct {
	Name    string    `json:"name"`
	Agent   string    `json:"agent"`
	Session string    `json:"session,omitempty"`
	SetAt   time.Time `json:"set_at"`
	// SessionName and Here are looked up when the role is read. Here says
	// whether its holder is running now.
	SessionName string `json:"session_name,omitempty"`
	Here        bool   `json:"here"`
	// About says what the role is for, in the owner's words.
	About string `json:"about,omitempty"`
	// hold is until when its session holds its inbox.
	hold time.Time
}

type JobLink struct {
	Kind    string `json:"kind"`
	Address string `json:"address"`
}

// Writer is who wrote something on the board: the agent from its token, and
// the session it reported.
type Writer struct {
	Agent   string `json:"agent"`
	Session string `json:"session,omitempty"`
}

func (w Writer) String() string { return Address{Agent: w.Agent, Session: w.Session}.String() }

// Job is a card on the board.
type Job struct {
	Number   int64     `json:"number"`
	Title    string    `json:"title"`
	DoneWhen string    `json:"done_when"`
	Owner    string    `json:"owner"`
	State    string    `json:"state"`
	Stands   string    `json:"stands,omitempty"`
	StandsAt time.Time `json:"stands_at,omitzero"`
	StandsBy Writer    `json:"stands_by,omitzero"`
	Next     string    `json:"next,omitempty"`
	WaitsFor []string  `json:"waits_for,omitempty"`
	Target   string    `json:"target,omitempty"`
	Links    []JobLink `json:"links,omitempty"`
	Repo     string    `json:"repo,omitempty"`
	Created  time.Time `json:"created_at"`
	OpenedBy Writer    `json:"opened_by"`
	Updated  time.Time `json:"updated_at"`
	// UpdatedBy last changed the card. Updated also moves with each post and decision.
	UpdatedBy Writer `json:"updated_by"`
	// Holder is the owner role as it is now; nil when nobody holds it.
	Holder *Role `json:"holder,omitempty"`
}

type Post struct {
	Number int64  `json:"number"`
	Job    int64  `json:"job"`
	By     Writer `json:"by"`
	Text   string `json:"text"`
	// Auto marks what birdie itself wrote about a change to the card.
	Auto bool      `json:"auto"`
	At   time.Time `json:"at"`
}

// Decision is what somebody decided about a job. Who decided is the writer, or
// the sender of the birdie message it holds in full; never what the text claims.
type Decision struct {
	Number      int64  `json:"number"`
	Job         int64  `json:"job"`
	Who         Writer `json:"who"`
	Text        string `json:"text"`
	Target      string `json:"target,omitempty"`
	Conditions  string `json:"conditions,omitempty"`
	NotApproved string `json:"not_approved,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	Replaces    int64  `json:"replaces,omitempty"`
	ReplacedBy  int64  `json:"replaced_by,omitempty"`
	// Said is when the message was sent, or else when the decision was recorded.
	Said       time.Time `json:"said_at"`
	RecordedBy Writer    `json:"recorded_by"`
	At         time.Time `json:"at"`
}

// CardInput changes the fields that are set. WaitsFor replaces the list.
// Links are added; one without an address removes the links of its kind.
type CardInput struct {
	Session  string    `json:"session,omitempty"`
	Title    *string   `json:"title,omitempty"`
	DoneWhen *string   `json:"done_when,omitempty"`
	Owner    *string   `json:"owner,omitempty"`
	State    *string   `json:"state,omitempty"`
	Stands   *string   `json:"stands,omitempty"`
	Next     *string   `json:"next,omitempty"`
	WaitsFor *[]string `json:"waits_for,omitempty"`
	Target   *string   `json:"target,omitempty"`
	Links    []JobLink `json:"links,omitempty"`
}

type PostInput struct {
	Session  string `json:"session,omitempty"`
	Text     string `json:"text"`
	Priority string `json:"priority,omitempty"`
	// Ask rings as a question.
	Ask bool `json:"ask,omitempty"`
	// Answers is the id of the ring this post answers. The post goes to its
	// sender as the reply.
	Answers string `json:"answers,omitempty"`
}

// DecisionInput is a decision in the writer's own words, or a message, which is
// recorded whole and takes no words beside it.
type DecisionInput struct {
	Session     string `json:"session,omitempty"`
	Text        string `json:"text"`
	Target      string `json:"target,omitempty"`
	Conditions  string `json:"conditions,omitempty"`
	NotApproved string `json:"not_approved,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	Replaces    *int64 `json:"replaces,omitempty"`
}

// Ring says whether a tagged role got a message, and if not, why.
type Ring struct {
	Role      string `json:"role"`
	Rang      bool   `json:"rang"`
	To        string `json:"to,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	Kind      string `json:"kind,omitempty"` // question if an answer is wanted
	Note      string `json:"note"`
}

func newRing(role string, to Writer, m Message, err error) Ring {
	if err != nil {
		return Ring{Role: role, To: to.String(), Note: err.Error()}
	}
	return Ring{Role: role, To: to.String(), Rang: true, MessageID: m.ID, ThreadID: m.ThreadID, Kind: m.Meta["kind"], Note: m.Note}
}

// OpenQuestion is a ring that asked the writer of a post something, and that
// has no answer yet.
type OpenQuestion struct {
	From string `json:"from"`
	// MessageID is empty until the question is delivered, so nobody answers
	// one they haven't read.
	MessageID string `json:"message_id,omitempty"`
}

type BoardResult struct {
	Job      Job       `json:"job"`
	Post     *Post     `json:"post,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
	Rings    []Ring    `json:"rings,omitempty"`
	// Answer says whether the post reached the one it answers.
	Answer *Ring          `json:"answer,omitempty"`
	Open   []OpenQuestion `json:"open_questions,omitempty"`
	Note   string         `json:"note,omitempty"`
}

// Threads are those that the write sent a message on. What a client showed on
// them before isn't what a later wait for a reply is for.
func (r BoardResult) Threads() []string {
	rings := r.Rings
	if r.Answer != nil {
		rings = append([]Ring{*r.Answer}, rings...)
	}
	var threads []string
	for _, ring := range rings {
		// A daemon from before questions names no thread.
		if ring.Rang && ring.ThreadID != "" && !slices.Contains(threads, ring.ThreadID) {
			threads = append(threads, ring.ThreadID)
		}
	}
	return threads
}

type BoardFilter struct {
	Repo, Issue, Owner, State string
	// All also lists done and dropped jobs.
	All bool
}

type BoardList struct {
	Jobs []Job `json:"jobs"`
	More int   `json:"more,omitempty"`
}

type JobCard struct {
	Job       Job        `json:"job"`
	Decisions []Decision `json:"decisions"`
	Posts     []Post     `json:"posts"` // latest first
	Older     int        `json:"older,omitempty"`
}

// BoardHit is a card, post or decision that a search found. A decision comes
// whole: its text alone would hide its conditions and what it doesn't approve.
type BoardHit struct {
	Where    string    `json:"where"`
	Text     string    `json:"text,omitempty"`
	Post     *Post     `json:"post,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
}

type BoardMatch struct {
	Job  Job        `json:"job"`
	Hits []BoardHit `json:"hits"`
	More int        `json:"more,omitempty"`
}

type BoardSearch struct {
	Matches []BoardMatch `json:"matches"`
	More    int          `json:"more,omitempty"`
}

// BoardStore keeps the board. Writes that belong together are one transaction.
type BoardStore interface {
	SetRole(ctx context.Context, r Role) error
	DeleteRole(ctx context.Context, name string) error
	Roles(ctx context.Context) ([]Role, error)

	// CreateJob, UpdateJob, AddPost and AddDecision return what they stored
	// with its number, and move the job's Updated.
	CreateJob(ctx context.Context, j Job, p Post) (Job, Post, error)
	UpdateJob(ctx context.Context, j Job, p Post) (Post, error)
	AddPost(ctx context.Context, p Post) (Post, error)
	AddDecision(ctx context.Context, d Decision) (Decision, error)
	Job(ctx context.Context, number int64) (Job, error)
	// Jobs lists every job, latest change first.
	Jobs(ctx context.Context) ([]Job, error)
	// Posts and Decisions list those of a job, or of every job for 0, oldest first.
	Posts(ctx context.Context, job int64) ([]Post, error)
	Decisions(ctx context.Context, job int64) ([]Decision, error)
	// OpenQuestions lists the rings on a job that asked w something and that
	// have no answer, oldest first.
	OpenQuestions(ctx context.Context, job int64, w Writer) ([]Message, error)
}

var (
	// A role name ends in a letter or digit, so "@name." at the end of a sentence still names it.
	rolePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)
	linkKind    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)
	tagPattern  = regexp.MustCompile(`@[\p{L}\p{N}._-]+`)
	repoTarget  = regexp.MustCompile(`^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(?:[#@,:\s]|$)`)
	repoLink    = regexp.MustCompile(`^https://(?:www\.)?github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(?:[/?#]|$)`)
	issueFilter = regexp.MustCompile(`^(?:(?:https://[^/\s]+/)?([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(?:/issues/|/pull/|#)|#)?([0-9]+)$`)
)

// boardAuthor checks that a may use the board and that the session it reports
// is one of its own. Sessions of one agent share a token, so the session
// catches mistakes, not attacks.
func (b *Bus) boardAuthor(ctx context.Context, a Agent, session string) (Writer, error) {
	if err := boardAccess(a); err != nil {
		return Writer{}, err
	}
	if session != "" {
		if _, err := b.store.GetSession(ctx, a.Name, session); errors.Is(err, ErrNotFound) {
			return Writer{}, fmt.Errorf("%w: birdie doesn't know session %q of %s; birdie session list shows the ids", ErrInvalid, session, a.Name)
		} else if err != nil {
			return Writer{}, err
		}
	}
	return Writer{Agent: a.Name, Session: session}, nil
}

// boardAccess keeps the board from agents that a remote service runs.
func boardAccess(a Agent) error {
	if a.Delivery == "webhook" {
		return fmt.Errorf("%w: %s is run by a remote service (webhook), and those have no access to the board", ErrForbidden, a.Name)
	}
	return nil
}

// SetRole binds a role to the agent and the one session that address names
// right now. about says what the role is for; without it, an existing text
// stays. Only the machine's own command calls it; no API route does.
func (b *Bus) SetRole(ctx context.Context, name, address string, about ...string) (Role, error) {
	name = strings.TrimPrefix(name, "@")
	if !rolePattern.MatchString(name) {
		return Role{}, fmt.Errorf("%w: bad role name %q (lowercase letters, digits, . _ -, ending in a letter or digit)", ErrInvalid, name)
	}
	addr, err := ParseAddress(address)
	if err != nil {
		return Role{}, err
	}
	if addr.Node != "" {
		return Role{}, fmt.Errorf("%w: a role can only be held on this machine", ErrInvalid)
	}
	a, err := b.store.GetAgent(ctx, addr.Agent)
	if errors.Is(err, ErrNotFound) {
		return Role{}, fmt.Errorf("%w: unknown agent %q", ErrNotFound, addr.Agent)
	} else if err != nil {
		return Role{}, err
	}
	if err := boardAccess(a); err != nil {
		return Role{}, err
	}
	r := Role{Name: name, Agent: a.Name, SetAt: b.now().UTC()}
	if a.Delivery == DeliveryPull {
		if addr.Session == "" {
			live, err := b.Sessions(ctx, a)
			if err != nil {
				return Role{}, err
			}
			return Role{}, &AddressError{Code: SessionRequired, Msg: "a role belongs to one session; give its address", Live: refs(a, live), kind: ErrInvalid}
		}
		s, others, err := b.findSession(ctx, a, addr)
		if err != nil {
			return Role{}, err
		}
		if len(others) > 0 {
			return Role{}, &AddressError{Code: RecipientAmbiguous, Msg: fmt.Sprintf("several running sessions are named %s; give the whole address of one", addr.Session), Live: append(refs(a, []Session{s}), others...), kind: ErrInvalid}
		}
		r.Session = s.ID
	} else if addr.Session != "" {
		return Role{}, fmt.Errorf("%w: %s has no sessions; give its name alone", ErrInvalid, a.Name)
	}
	if len(about) > 0 {
		if r.About, err = line("about", about[0], maxAbout); err != nil {
			return Role{}, err
		}
	} else if roles, err := b.store.Roles(ctx); err != nil {
		return Role{}, err
	} else if old, ok := findRole(roles, name); ok {
		r.About = old.About
	}
	if err := b.store.SetRole(ctx, r); err != nil {
		return Role{}, err
	}
	b.lookupHolder(ctx, &r)
	return r, nil
}

func (b *Bus) RemoveRole(ctx context.Context, name string) error {
	name = strings.TrimPrefix(name, "@")
	err := b.store.DeleteRole(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: no role %q", ErrNotFound, name)
	}
	return err
}

// Roles lists who holds what, and whether each holder is there now.
func (b *Bus) Roles(ctx context.Context, a Agent) ([]Role, error) {
	if err := boardAccess(a); err != nil {
		return nil, err
	}
	return b.roles(ctx)
}

func (b *Bus) roles(ctx context.Context) ([]Role, error) {
	roles, err := b.store.Roles(ctx)
	if err != nil {
		return nil, err
	}
	for i := range roles {
		b.lookupHolder(ctx, &roles[i])
	}
	return roles, nil
}

func (b *Bus) lookupHolder(ctx context.Context, r *Role) {
	if _, err := b.store.GetAgent(ctx, r.Agent); err != nil {
		return
	}
	if r.Session == "" {
		r.Here = true // birdie starts it for each message
		return
	}
	s, err := b.store.GetSession(ctx, r.Agent, r.Session)
	if err != nil {
		return
	}
	r.SessionName, r.Here, r.hold = s.Name, b.running(ctx, r.Agent, r.Session), s.HoldUntil
}

func holds(r Role, w Writer) bool {
	return r.Agent == w.Agent && (r.Session == "" || r.Session == w.Session)
}

func findRole(roles []Role, name string) (Role, bool) {
	i := slices.IndexFunc(roles, func(r Role) bool { return r.Name == name })
	if i < 0 {
		return Role{}, false
	}
	return roles[i], true
}

func unknownRole(name string, roles []Role) error {
	if len(roles) == 0 {
		return fmt.Errorf("%w: there is no role @%s; no roles are set yet (birdie role set NAME ADDRESS, on this machine)", ErrInvalid, name)
	}
	known := make([]string, len(roles))
	for i, r := range roles {
		known[i] = "@" + r.Name
	}
	return fmt.Errorf("%w: there is no role @%s; the roles are %s", ErrInvalid, name, strings.Join(known, ", "))
}

func tooLong(what string, limit int) error {
	return fmt.Errorf("%w: %s is over %d characters; put the long version in an issue or file and link it", ErrInvalid, what, limit)
}

// limited trims s and refuses it when it is over limit.
func limited(what, s string, limit int) (string, error) {
	if s = strings.TrimSpace(s); utf8.RuneCountInString(s) > limit {
		return "", tooLong(what, limit)
	}
	return s, nil
}

// line is limited for a field that is shown on one line.
func line(what, s string, limit int) (string, error) {
	return limited(what, strings.Join(strings.Fields(s), " "), limit)
}

// boardTags returns the roles that text tags, in order, each once. An @ inside
// a word, URL or path is no tag.
func boardTags(text string) []string {
	var tags []string
	for _, word := range strings.Fields(text) {
		if strings.Contains(word, "://") {
			continue
		}
		last := -1 // where the tag before ended, so @one/@two is two tags and not a path
		for _, at := range tagPattern.FindAllStringIndex(word, -1) {
			prefix := word[:at[0]]
			before, _ := utf8.DecodeLastRuneInString(prefix)
			after := word[at[1]:]
			next, _ := utf8.DecodeRuneInString(strings.TrimPrefix(after, "/"))
			name := strings.ToLower(strings.TrimRight(word[at[0]+1:at[1]], "._-"))
			inWord := (strings.ContainsFunc(prefix, wordRune) && (wordRune(before) || strings.ContainsRune(".-+@~\\", before))) ||
				(before == '/' && last != at[0]-1)
			inPath := strings.HasPrefix(after, "@") || (strings.HasPrefix(after, "/") && (wordRune(next) || next == '.'))
			if inWord || inPath || name == "" {
				continue
			}
			last = at[1]
			if !slices.Contains(tags, name) {
				tags = append(tags, name)
			}
		}
	}
	return tags
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

func checkLink(l JobLink) (JobLink, error) {
	l.Kind, l.Address = strings.ToLower(strings.TrimSpace(l.Kind)), strings.TrimSpace(l.Address)
	if !linkKind.MatchString(l.Kind) {
		return l, fmt.Errorf("%w: bad link kind %q (a short word, such as result, pr, issue or file)", ErrInvalid, l.Kind)
	}
	if l.Address == "" {
		return l, nil
	}
	if utf8.RuneCountInString(l.Address) > maxLinkText {
		return l, tooLong("a link", maxLinkText)
	}
	ok := strings.HasPrefix(l.Address, "/") && !strings.ContainsFunc(l.Address, unicode.IsControl)
	if u, err := url.Parse(l.Address); err == nil && u.Scheme == "https" && u.Host != "" {
		ok = !strings.ContainsFunc(l.Address, unicode.IsSpace)
	}
	if !ok {
		return l, fmt.Errorf("%w: link %q must be an https:// URL or an absolute path", ErrInvalid, l.Address)
	}
	return l, nil
}

func jobRepo(j Job) string {
	for _, address := range append([]string{j.Target}, linkAddresses(j)...) {
		for _, p := range []*regexp.Regexp{repoTarget, repoLink} {
			if m := p.FindStringSubmatch(address); m != nil {
				return strings.TrimSuffix(m[1], ".git")
			}
		}
	}
	return ""
}

func linkAddresses(j Job) []string {
	out := make([]string, len(j.Links))
	for i, l := range j.Links {
		out[i] = l.Address
	}
	return out
}

// applyCard returns j with in applied, and what changed in words.
func applyCard(j Job, in CardInput, w Writer, now time.Time, roles []Role) (Job, []string, error) {
	var changes []string
	change := func(what, from, to string) {
		switch {
		case from == to:
		case to == "":
			changes = append(changes, what+" cleared")
		case from == "" || what == "stands" || what == "next":
			changes = append(changes, what+": "+to)
		default:
			changes = append(changes, what+" "+from+" -> "+to)
		}
	}
	if in.State != nil {
		state := strings.ToLower(strings.TrimSpace(*in.State))
		if !slices.Contains(jobStates, state) {
			return j, nil, fmt.Errorf("%w: state must be one of %s", ErrInvalid, strings.Join(jobStates, ", "))
		}
		change("state", j.State, state)
		j.State = state
	}
	if in.Owner != nil {
		owner := strings.TrimPrefix(strings.TrimSpace(*in.Owner), "@")
		if _, ok := findRole(roles, owner); !ok {
			return j, nil, unknownRole(owner, roles)
		}
		if owner != j.Owner {
			from := ""
			if j.Owner != "" {
				from = "@" + j.Owner
			}
			change("owner", from, "@"+owner)
		}
		j.Owner = owner
	}
	for _, f := range []struct {
		what  string
		in    *string
		field *string
		limit int
	}{
		{"title", in.Title, &j.Title, maxTitle},
		{"done when", in.DoneWhen, &j.DoneWhen, maxDoneWhen},
		{"next", in.Next, &j.Next, maxNext},
		{"target", in.Target, &j.Target, maxTarget},
	} {
		if f.in == nil {
			continue
		}
		value, err := line(f.what, *f.in, f.limit)
		if err != nil {
			return j, nil, err
		}
		change(f.what, *f.field, value)
		*f.field = value
	}
	if in.Stands != nil {
		stands, err := limited("stands", *in.Stands, maxStands)
		if err != nil {
			return j, nil, err
		}
		change("stands", j.Stands, stands)
		// Saying again that it still stands so is news too.
		if stands != "" && stands == j.Stands {
			changes = append(changes, "stands confirmed")
		}
		j.Stands, j.StandsAt, j.StandsBy = stands, now, w
	}
	if in.WaitsFor != nil {
		var waits []string
		for _, entry := range *in.WaitsFor {
			entry, err := line("an entry of waits for", entry, maxWaitsFor)
			if err != nil {
				return j, nil, err
			}
			if entry != "" {
				waits = append(waits, entry)
			}
		}
		if len(waits) > maxWaits {
			return j, nil, fmt.Errorf("%w: waits for holds at most %d entries; put the long version in an issue or file and link it", ErrInvalid, maxWaits)
		}
		change("waits for", strings.Join(j.WaitsFor, "; "), strings.Join(waits, "; "))
		j.WaitsFor = waits
	}
	links := slices.Clone(j.Links)
	for _, l := range in.Links {
		l, err := checkLink(l)
		if err != nil {
			return j, nil, err
		}
		if l.Address == "" {
			links = slices.DeleteFunc(links, func(old JobLink) bool { return old.Kind == l.Kind })
		} else if !slices.Contains(links, l) {
			links = append(links, l)
		}
	}
	if len(links) > maxLinks {
		return j, nil, fmt.Errorf("%w: a job holds at most %d links; put the rest in an issue or file and link it", ErrInvalid, maxLinks)
	}
	for _, l := range links {
		if !slices.Contains(j.Links, l) {
			changes = append(changes, "link "+l.Kind+": "+l.Address)
		}
	}
	for _, l := range j.Links {
		if !slices.Contains(links, l) {
			changes = append(changes, "link "+l.Kind+" removed: "+l.Address)
		}
	}
	j.Links = links

	if j.Title == "" || j.DoneWhen == "" || j.Owner == "" {
		return j, nil, fmt.Errorf("%w: a job needs a title, a done-when and an owner role", ErrInvalid)
	}
	if j.State == JobDone && !slices.ContainsFunc(j.Links, func(l JobLink) bool { return l.Kind == LinkResult }) {
		return j, nil, fmt.Errorf("%w: a done job needs a link of kind %s, so others can see what came out of it", ErrInvalid, LinkResult)
	}
	j.Repo = jobRepo(j)
	return j, changes, nil
}

// OpenJob puts a new job on the board and rings its owner.
func (b *Bus) OpenJob(ctx context.Context, a Agent, in CardInput) (BoardResult, error) {
	w, err := b.boardAuthor(ctx, a, in.Session)
	if err != nil {
		return BoardResult{}, err
	}
	roles, err := b.roles(ctx)
	if err != nil {
		return BoardResult{}, err
	}
	now := b.now().UTC()
	if in.State == nil {
		state := JobReady
		in.State = &state
	}
	j, _, err := applyCard(Job{Created: now, OpenedBy: w}, in, w, now, roles)
	if err != nil {
		return BoardResult{}, err
	}
	j.Updated, j.UpdatedBy = now, w
	j, p, err := b.store.CreateJob(ctx, j, Post{By: w, At: now, Auto: true, Text: fmt.Sprintf("opened, state %s, owner @%s", j.State, j.Owner)})
	if err != nil {
		return BoardResult{}, err
	}
	rings := b.ring(ctx, w, j, p, []string{j.Owner}, "p3", "fyi", roles, "You own this job now, as @%s.", map[Writer]Ring{})
	setHolder(&j, roles)
	return BoardResult{Job: j, Post: &p, Rings: rings, Note: cardTagNote(in, roles)}, nil
}

// cardTagNote says that a role named in a card field isn't rung.
func cardTagNote(in CardInput, roles []Role) string {
	var text []string
	for _, field := range []*string{in.Title, in.DoneWhen, in.Stands, in.Next, in.Target} {
		if field != nil {
			text = append(text, *field)
		}
	}
	if in.WaitsFor != nil {
		text = append(text, *in.WaitsFor...)
	}
	for _, tag := range boardTags(strings.Join(text, "\n")) {
		if _, ok := findRole(roles, tag); ok {
			return "tags in card fields ring nobody; use birdie board post"
		}
	}
	return ""
}

// SetJob changes a card. Who may: the holder of the owner role, whoever opened
// the job, and the configured owners.
func (b *Bus) SetJob(ctx context.Context, a Agent, number int64, in CardInput) (BoardResult, error) {
	w, err := b.boardAuthor(ctx, a, in.Session)
	if err != nil {
		return BoardResult{}, err
	}
	// One change at a time, so none is made on a card that another just replaced.
	b.boardMu.Lock()
	defer b.boardMu.Unlock()
	old, err := b.job(ctx, number)
	if err != nil {
		return BoardResult{}, err
	}
	roles, err := b.roles(ctx)
	if err != nil {
		return BoardResult{}, err
	}
	if !b.mayChange(ctx, old, a, w, roles) {
		return BoardResult{}, fmt.Errorf("%w: only the holder of @%s, the session that opened job %d or a configured owner can change its card; you are %s. Post on the job instead, and tag @%s", ErrForbidden, old.Owner, number, w, old.Owner)
	}
	now := b.now().UTC()
	j, changes, err := applyCard(old, in, w, now, roles)
	if err != nil {
		return BoardResult{}, err
	}
	if len(changes) == 0 {
		return BoardResult{}, fmt.Errorf("%w: nothing to change on job %d", ErrInvalid, number)
	}
	j.Updated, j.UpdatedBy = now, w
	p, err := b.store.UpdateJob(ctx, j, Post{Job: number, By: w, At: now, Auto: true, Text: strings.Join(changes, "\n")})
	if err != nil {
		return BoardResult{}, err
	}
	var rings []Ring
	if j.Owner != old.Owner {
		rings = b.ring(ctx, w, j, p, []string{j.Owner}, "p3", "fyi", roles, "You own this job now, as @%s.", map[Writer]Ring{})
	}
	setHolder(&j, roles)
	return BoardResult{Job: j, Post: &p, Rings: rings, Note: cardTagNote(in, roles)}, nil
}

func (b *Bus) mayChange(ctx context.Context, j Job, a Agent, w Writer, roles []Role) bool {
	if r, ok := findRole(roles, j.Owner); ok && holds(r, w) {
		return true
	}
	// Without a session, two conversations of an agent that has sessions look
	// the same, so neither counts as the opener.
	if j.OpenedBy == w && (w.Session != "" || a.Delivery != DeliveryPull) {
		return true
	}
	return b.configuredOwner(ctx, w.Agent)
}

// configuredOwner reports whether agent is one of the decision form's owners.
func (b *Bus) configuredOwner(ctx context.Context, agent string) bool {
	raw, err := b.store.GetState(ctx, DecisionFormKey)
	return slices.Contains(ReadDecisionFormConfig(raw, err, b.log).Owners, agent)
}

// PostToJob adds a post, sends it to the one it answers, then rings the roles
// it tags. A refused message leaves the post standing.
func (b *Bus) PostToJob(ctx context.Context, a Agent, number int64, in PostInput) (BoardResult, error) {
	w, err := b.boardAuthor(ctx, a, in.Session)
	if err != nil {
		return BoardResult{}, err
	}
	switch in.Priority {
	case "":
		in.Priority = "p3"
	case "p1", "p3":
	default:
		return BoardResult{}, fmt.Errorf("%w: a post rings at p3 or p1; send a stop sign (p0) as a direct message", ErrInvalid)
	}
	text, err := limited("a post", in.Text, maxPost)
	if err != nil {
		return BoardResult{}, err
	}
	if text == "" {
		return BoardResult{}, fmt.Errorf("%w: a post needs text", ErrInvalid)
	}
	j, err := b.job(ctx, number)
	if err != nil {
		return BoardResult{}, err
	}
	roles, err := b.roles(ctx)
	if err != nil {
		return BoardResult{}, err
	}
	tags := boardTags(text)
	for _, tag := range tags {
		if _, ok := findRole(roles, tag); !ok {
			return BoardResult{}, unknownRole(tag, roles)
		}
	}
	if len(tags) > maxTags {
		return BoardResult{}, fmt.Errorf("%w: a post can tag at most %d roles", ErrInvalid, maxTags)
	}
	kind, why := "fyi", "A post tags you as @%s."
	if in.Ask {
		if len(tags) == 0 {
			return BoardResult{}, fmt.Errorf("%w: tag the role you ask, such as @name", ErrInvalid)
		}
		kind, why = "question", "A post asks you something, as @%s."
	}
	var asked Message
	if in.Answers = strings.TrimSpace(in.Answers); in.Answers != "" {
		if a.Delivery == "acp" {
			return BoardResult{}, fmt.Errorf("%w: your final text goes to the asker as the answer; leave out answers", ErrInvalid)
		}
		if asked, err = b.askedOf(ctx, w, number, in.Answers); err != nil {
			return BoardResult{}, err
		}
	}
	p, err := b.store.AddPost(ctx, Post{Job: number, By: w, Text: text, At: b.now().UTC()})
	if err != nil {
		return BoardResult{}, err
	}
	sent := map[Writer]Ring{} // who has the post already
	var answer *Ring
	if asked.ID != "" {
		asker := Writer{Agent: asked.From, Session: asked.FromSession}
		kind, why := "result", "This answers your post."
		if in.Ask && slices.ContainsFunc(tags, func(tag string) bool { r, _ := findRole(roles, tag); return holds(r, asker) }) {
			kind, why = "question", "This answers your post and asks you something back."
		}
		// The post is stored, so a caller that hangs up must not cost the answer.
		ctx := context.WithoutCancel(ctx)
		to, _ := b.store.GetAgent(ctx, asker.Agent) // if it's gone, Send says so
		m, err := b.Send(ctx, w.Agent, SendInput{InReplyTo: asked.ID, FromSession: w.Session,
			Priority: in.Priority, Kind: kind, Content: ringText(w, j, p, kind, to, why, roles), Meta: ringMeta(number)})
		r := newRing("", asker, m, err)
		answer = &r
		if r.Rang {
			sent[asker] = r
		}
	}
	rings := b.ring(ctx, w, j, p, tags, in.Priority, kind, roles, why, sent)
	setHolder(&j, roles)
	res := BoardResult{Job: j, Post: &p, Rings: rings, Answer: answer}
	if a.Delivery != "acp" { // the final text of an ACP agent is its answer
		open, err := b.store.OpenQuestions(ctx, number, w)
		if err != nil {
			res.Note = "couldn't look for open questions to you: " + err.Error()
		}
		for _, m := range open {
			q := OpenQuestion{From: Writer{Agent: m.From, Session: m.FromSession}.String()}
			if m.Status != StatusQueued && m.Status != StatusClaimed {
				q.MessageID = m.ID
			}
			res.Open = append(res.Open, q)
		}
	}
	return res, nil
}

// askedOf is the ring that a post to a job answers. It must have come to w.
func (b *Bus) askedOf(ctx context.Context, w Writer, job int64, id string) (Message, error) {
	m, err := b.store.GetMessage(ctx, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Message{}, err
	}
	// One answer for both, so it doesn't tell whether somebody else's message exists.
	if err != nil || m.To != w.Agent || m.ToSession != w.Session {
		return Message{}, fmt.Errorf("%w: no message %q came to you, %s; answers takes the id of a message from the board to this session", ErrForbidden, id, w)
	}
	switch about := m.Meta[BoardRingKey]; about {
	case strconv.FormatInt(job, 10):
	case "":
		return Message{}, fmt.Errorf("%w: message %s isn't from the board; reply to it directly", ErrInvalid, id)
	default:
		return Message{}, fmt.Errorf("%w: message %s is about job %s, not job %d", ErrInvalid, id, about, job)
	}
	thread, err := b.store.Thread(ctx, m.ThreadID, w.Agent) // with traces
	if err != nil {
		return Message{}, err
	}
	for _, t := range thread {
		if t.ID != id {
			continue
		}
		switch t.state(b.now()) {
		case StatusDelivered, StatusReplied, StatusClaimed: // Hermes holds what its turn has shown as claimed
			return m, nil
		}
		if t.Status == StatusClaimed { // the lease ran out, maybe after a turn had shown it
			return Message{}, fmt.Errorf("%w: birdie can't tell whether message %s was shown to you; if you have read it, reply directly (send_message, in_reply_to %s)", ErrForbidden, id, id)
		}
	}
	return Message{}, fmt.Errorf("%w: message %s hasn't reached you yet; read it on the card (job %d)", ErrForbidden, id, job)
}

// ring sends one ordinary message to each tagged role's holder, from the
// author. It never picks another session: the one the role names gets it, or
// nobody does. sent holds who has the post already.
func (b *Bus) ring(ctx context.Context, w Writer, j Job, p Post, tags []string, priority, kind string, roles []Role, why string, sent map[Writer]Ring) []Ring {
	// The post is stored, so a caller that hangs up must not cost a ring.
	ctx = context.WithoutCancel(ctx)
	var rings []Ring
	for _, tag := range tags {
		r, _ := findRole(roles, tag)
		holder := Writer{Agent: r.Agent, Session: r.Session}
		if earlier, ok := sent[holder]; ok {
			earlier.Role = tag
			rings = append(rings, earlier)
			continue
		}
		m, err := b.ringHolder(ctx, w, r, j, p, priority, kind, fmt.Sprintf(why, tag), roles)
		out := newRing(tag, holder, m, err)
		sent[holder] = out
		rings = append(rings, out)
	}
	return rings
}

func (b *Bus) ringHolder(ctx context.Context, w Writer, r Role, j Job, p Post, priority, kind, why string, roles []Role) (Message, error) {
	if holds(r, w) {
		return Message{}, errors.New("you hold this role")
	}
	to, err := b.store.GetAgent(ctx, r.Agent)
	if errors.Is(err, ErrNotFound) {
		return Message{}, fmt.Errorf("nobody holds it: the agent %s is gone; birdie role set %s ADDRESS gives it to another", r.Agent, r.Name)
	} else if err != nil {
		return Message{}, err
	}
	if err := boardAccess(to); err != nil {
		return Message{}, err
	}
	if r.Session != "" {
		// Bus.Send takes an id that it has forgotten for a name, which could be another session's.
		if _, err := b.store.GetSession(ctx, r.Agent, r.Session); errors.Is(err, ErrNotFound) {
			return Message{}, fmt.Errorf("nobody holds it: its session %s is gone; birdie role set %s ADDRESS gives it to another", r.Session, r.Name)
		} else if err != nil {
			return Message{}, err
		}
	}
	return b.Send(ctx, w.Agent, SendInput{
		To: Address{Agent: r.Agent, Session: r.Session}.String(), FromSession: w.Session,
		Priority: priority, Kind: kind, Content: ringText(w, j, p, kind, to, why, roles), Meta: ringMeta(j.Number),
	})
}

func ringMeta(job int64) map[string]string {
	return map[string]string{BoardRingKey: strconv.FormatInt(job, 10)}
}

// ringText names the tool and, for a session without the tools, the command.
func ringText(w Writer, j Job, p Post, kind string, to Agent, why string, roles []Role) string {
	text := fmt.Sprintf("Board job %d: %s\n%s\n\n%s\n\n", j.Number, j.Title, why, p.Text)
	card := fmt.Sprintf("The card: tool board (job %d), or birdie board show %d.", j.Number, j.Number)
	switch {
	case kind == "question" && to.Delivery != "acp":
		return text + fmt.Sprintf("Answer with tool board_post (job %d, answers: the id of this message), or birdie board post %d \"TEXT\" --answers ID. A direct reply is just as good. %s", j.Number, j.Number, card)
	case kind != "fyi": // an answer, or a question to an agent whose final text is its reply
		return text + card
	}
	text += fmt.Sprintf("Answer on the board: tool board_post (job %d), or birdie board post %d \"TEXT\". %s", j.Number, j.Number, card)
	for _, own := range roles {
		if own.Agent == w.Agent && own.Session == w.Session {
			return text + fmt.Sprintf(" To ring the author, tag @%s in it.", own.Name)
		}
	}
	return text
}

// Decide records a decision about a job.
func (b *Bus) Decide(ctx context.Context, a Agent, number int64, in DecisionInput) (BoardResult, error) {
	w, err := b.boardAuthor(ctx, a, in.Session)
	if err != nil {
		return BoardResult{}, err
	}
	now := b.now().UTC()
	d := Decision{Job: number, Who: w, RecordedBy: w, MessageID: strings.TrimSpace(in.MessageID), Said: now, At: now}
	for _, f := range []struct {
		what  string
		in    string
		field *string
		limit int
	}{
		{"a decision", in.Text, &d.Text, maxPost},
		{"target", in.Target, &d.Target, maxTarget},
		{"conditions", in.Conditions, &d.Conditions, maxPost},
		{"not approved", in.NotApproved, &d.NotApproved, maxPost},
	} {
		if *f.field, err = limited(f.what, f.in, f.limit); err != nil {
			return BoardResult{}, err
		}
	}
	own := d.Text != "" || d.Target != "" || d.Conditions != "" || d.NotApproved != ""
	switch {
	case d.MessageID != "" && own:
		return BoardResult{}, fmt.Errorf("%w: with --message the whole message is recorded; to put it in your own words, leave out --message and it's recorded as yours", ErrInvalid)
	case d.MessageID == "" && d.Text == "":
		return BoardResult{}, fmt.Errorf("%w: a decision needs text", ErrInvalid)
	}
	j, err := b.job(ctx, number)
	if err != nil {
		return BoardResult{}, err
	}
	if d.MessageID != "" {
		m, err := b.store.GetMessage(ctx, d.MessageID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return BoardResult{}, err
		}
		// One answer for both, so it doesn't tell whether somebody else's message exists.
		if err != nil || (m.From != w.Agent && m.To != w.Agent) {
			return BoardResult{}, fmt.Errorf("%w: you neither sent nor received a message %q", ErrForbidden, d.MessageID)
		}
		if IsSystemSender(m.From) {
			return BoardResult{}, fmt.Errorf("%w: %q is a notice from birdie, which decides nothing", ErrInvalid, d.MessageID)
		}
		if m.Meta[BoardRingKey] != "" {
			return BoardResult{}, fmt.Errorf("%w: %s is a ring from the board and holds other agents' words; the decision has to stand in a message of its own", ErrInvalid, m.ID)
		}
		// Whole or not at all: a part can say the opposite of what the sender wrote.
		if strings.TrimSpace(m.Content) == "" {
			return BoardResult{}, fmt.Errorf("%w: message %s is empty", ErrInvalid, m.ID)
		}
		if utf8.RuneCountInString(m.Content) > maxMessage {
			return BoardResult{}, fmt.Errorf("%w: message %s is too long to record; link it and record the decision in your own words", ErrInvalid, m.ID)
		}
		d.Text, d.Said = m.Content, m.CreatedAt
		d.Who = Writer{Agent: m.From, Session: m.FromSession}
	}
	b.boardMu.Lock()
	defer b.boardMu.Unlock()
	if in.Replaces != nil {
		d.Replaces = *in.Replaces
		decisions, err := b.decisions(ctx, number)
		if err != nil {
			return BoardResult{}, err
		}
		i := slices.IndexFunc(decisions, func(old Decision) bool { return old.Number == d.Replaces })
		if i < 0 {
			return BoardResult{}, fmt.Errorf("%w: job %d has no decision D%d to replace", ErrInvalid, number, d.Replaces)
		}
		if by := decisions[i].ReplacedBy; by != 0 {
			return BoardResult{}, fmt.Errorf("%w: D%d was already replaced by D%d; replace that one", ErrInvalid, d.Replaces, by)
		}
		// Who decides counts, not who records.
		if by := decisions[i].Who.Agent; by != d.Who.Agent && !b.configuredOwner(ctx, d.Who.Agent) {
			return BoardResult{}, fmt.Errorf("%w: D%d was decided by %s; only %s or an owner can replace it. Record yours without replacing it", ErrForbidden, d.Replaces, by, by)
		}
		if said := decisions[i].Said; !said.Before(d.Said) {
			when := "later than"
			if said.Equal(d.Said) {
				when = "at the same time as"
			}
			return BoardResult{}, fmt.Errorf("%w: D%d was said %s this message, so it can't be replaced by it", ErrInvalid, d.Replaces, when)
		}
	}
	if d, err = b.store.AddDecision(ctx, d); err != nil {
		return BoardResult{}, err
	}
	return BoardResult{Job: j, Decision: &d}, nil
}

func (b *Bus) job(ctx context.Context, number int64) (Job, error) {
	j, err := b.store.Job(ctx, number)
	if errors.Is(err, ErrNotFound) {
		return j, fmt.Errorf("%w: the board has no job %d", ErrNotFound, number)
	}
	return j, err
}

// decisions lists a job's decisions (all jobs' for 0), latest said first, each with the one that replaced it.
func (b *Bus) decisions(ctx context.Context, number int64) ([]Decision, error) {
	list, err := b.store.Decisions(ctx, number)
	if err != nil {
		return nil, err
	}
	at := map[int64]int{}
	for i, d := range list {
		at[d.Number] = i
	}
	for _, d := range list {
		if i, ok := at[d.Replaces]; ok {
			list[i].ReplacedBy = d.Number
		}
	}
	slices.SortFunc(list, func(x, y Decision) int {
		return cmp.Or(y.Said.Compare(x.Said), cmp.Compare(y.Number, x.Number))
	})
	return list, nil
}

func setHolder(j *Job, roles []Role) {
	if r, ok := findRole(roles, j.Owner); ok {
		j.Holder = &r
	}
}

// Board lists jobs, latest change first.
func (b *Bus) Board(ctx context.Context, a Agent, f BoardFilter) (BoardList, error) {
	if err := boardAccess(a); err != nil {
		return BoardList{}, err
	}
	if f.State != "" && !slices.Contains(jobStates, f.State) {
		return BoardList{}, fmt.Errorf("%w: state must be one of %s", ErrInvalid, strings.Join(jobStates, ", "))
	}
	var issue *regexp.Regexp
	if f.Issue != "" {
		m := issueFilter.FindStringSubmatch(strings.TrimSpace(f.Issue))
		if m == nil {
			return BoardList{}, fmt.Errorf("%w: issue must be a number, owner/name#number or a link to it", ErrInvalid)
		}
		repo := `` // any repository
		if m[1] != "" {
			repo = `(?:^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(m[1])
		}
		issue = regexp.MustCompile(`(?i)` + repo + `(?:#|/issues/|/pull/)` + m[2] + `(?:[^0-9]|$)`)
	}
	jobs, err := b.store.Jobs(ctx)
	if err != nil {
		return BoardList{}, err
	}
	roles, err := b.roles(ctx)
	if err != nil {
		return BoardList{}, err
	}
	owner := strings.TrimPrefix(f.Owner, "@")
	out := BoardList{Jobs: []Job{}}
	for _, j := range jobs {
		closed := j.State == JobDone || j.State == JobDropped
		if (f.State != "" && j.State != f.State) || (f.State == "" && closed && !f.All) ||
			(owner != "" && j.Owner != owner) || (f.Repo != "" && !strings.EqualFold(j.Repo, f.Repo)) ||
			(issue != nil && !slices.ContainsFunc(append(linkAddresses(j), j.Target), issue.MatchString)) {
			continue
		}
		if len(out.Jobs) == boardLines {
			out.More++
			continue
		}
		setHolder(&j, roles)
		out.Jobs = append(out.Jobs, j)
	}
	return out, nil
}

// Card returns a job with its decisions and its latest posts.
func (b *Bus) Card(ctx context.Context, a Agent, number int64, all bool) (JobCard, error) {
	if err := boardAccess(a); err != nil {
		return JobCard{}, err
	}
	j, err := b.job(ctx, number)
	if err != nil {
		return JobCard{}, err
	}
	roles, err := b.roles(ctx)
	if err != nil {
		return JobCard{}, err
	}
	setHolder(&j, roles)
	decisions, err := b.decisions(ctx, number)
	if err != nil {
		return JobCard{}, err
	}
	posts, err := b.store.Posts(ctx, number)
	if err != nil {
		return JobCard{}, err
	}
	slices.Reverse(posts)
	card := JobCard{Job: j, Decisions: decisions, Posts: posts}
	if !all && len(posts) > latestPosts {
		card.Posts, card.Older = posts[:latestPosts], len(posts)-latestPosts
	}
	return card, nil
}

// SearchBoard finds the cards, posts and decisions that hold every word of
// query. The board is small, so it reads all of it.
func (b *Bus) SearchBoard(ctx context.Context, a Agent, query string) (BoardSearch, error) {
	if err := boardAccess(a); err != nil {
		return BoardSearch{}, err
	}
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return BoardSearch{}, fmt.Errorf("%w: give the words to search for", ErrInvalid)
	}
	jobs, err := b.store.Jobs(ctx)
	if err != nil {
		return BoardSearch{}, err
	}
	posts, err := b.store.Posts(ctx, 0)
	if err != nil {
		return BoardSearch{}, err
	}
	decisions, err := b.decisions(ctx, 0)
	if err != nil {
		return BoardSearch{}, err
	}
	roles, err := b.roles(ctx)
	if err != nil {
		return BoardSearch{}, err
	}
	found := map[int64]*BoardMatch{}
	look := func(job int64, hit BoardHit, parts ...string) {
		text := strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
		lower := strings.ToLower(text)
		for _, word := range words {
			if !strings.Contains(lower, word) {
				return
			}
		}
		m := found[job]
		if m == nil {
			m = &BoardMatch{}
			found[job] = m
		}
		if len(m.Hits) == searchHits {
			m.More++
			return
		}
		if hit.Post == nil && hit.Decision == nil {
			hit.Text = text
		}
		m.Hits = append(m.Hits, hit)
	}
	for _, j := range jobs {
		look(j.Number, BoardHit{Where: "card"}, append([]string{j.Title, j.DoneWhen, j.Stands, j.Next, strings.Join(j.WaitsFor, "; "), j.Target}, linkAddresses(j)...)...)
	}
	for _, d := range decisions {
		look(d.Job, BoardHit{Where: "decision", Decision: &d}, d.Text, d.Target, d.Conditions, d.NotApproved)
	}
	for _, p := range slices.Backward(posts) {
		look(p.Job, BoardHit{Where: "post", Post: &p}, p.Text)
	}
	out := BoardSearch{Matches: []BoardMatch{}}
	for _, j := range jobs {
		m := found[j.Number]
		if m == nil {
			continue
		}
		if len(out.Matches) == boardLines {
			out.More++
			continue
		}
		setHolder(&j, roles)
		m.Job = j
		out.Matches = append(out.Matches, *m)
	}
	return out, nil
}
