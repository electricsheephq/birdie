package show

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"birdie/internal/bus"
)

const (
	directoryLines = 60
	// Codex cuts the middle out of an answer over 10,000 bytes (see
	// mcpserver.codexPage), and then nobody would know who is missing.
	directoryBytes = 9000
	addressWidth   = 30 // what comes after longer addresses isn't lined up
	maxDescription = 120
)

// Directory says whom one can write to, and for what.
type Directory struct {
	Agents []bus.Agent
	Roles  []bus.Role
	// Query keeps only the lines that contain it.
	Query string
	// All also lists closed sessions.
	All bool
	// Self is the session that asks, which isn't listed.
	Self bus.Writer
	// Tools is for an answer to a tool call (see Board).
	Tools bool
	Now   time.Time
}

// entry is one line: a reader that can be reached, or a closed session.
type entry struct {
	address string
	parts   []string
	closed  bool
	held    int
	// group puts holders of a role first, then agents, then other sessions.
	group int
}

// Text is the directory as plain text.
func (d Directory) Text() string {
	var open, closed []entry
	all, waiting := 0, 0
	d.Query = strings.TrimSpace(d.Query)
	for _, a := range d.Agents {
		for _, e := range d.entries(a) {
			found := d.Query == "" || e.contains(d.Query)
			switch {
			case !e.closed:
				all++
				if found {
					open = append(open, e.entry)
				}
			case found:
				closed = append(closed, e.entry)
				if e.held > 0 {
					waiting++
				}
			}
		}
	}
	slices.SortStableFunc(open, func(x, y entry) int { return x.group - y.group })
	slices.SortStableFunc(closed, func(x, y entry) int { return min(y.held, 1) - min(x.held, 1) })

	query := "`" + strings.ReplaceAll(plain(d.Query), "`", "'") + "`"
	var head string
	switch {
	case all == 0:
		head = "Nobody else can be reached now."
	case d.Query == "":
		head = fmt.Sprintf("Write to the address on the left. %d can be reached now.", all)
	case len(open) == 0:
		head = fmt.Sprintf("None of the %d that can be reached now match %s.", all, query)
	default:
		head = fmt.Sprintf("Write to the address on the left. %d of the %d that can be reached now match %s.", len(open), all, query)
	}
	lines, size := []string{head}, len(head)
	width := 0
	for _, e := range slices.Concat(open, closed) {
		width = max(width, min(len(e.address), addressWidth))
	}
	left := 0
	add := func(entries []entry) {
		for _, e := range entries {
			line := fmt.Sprintf("%-*s  %s", width, e.address, strings.Join(e.parts, " · "))
			// Two lines stay free: for the closed ones, and for what is left out.
			if left > 0 || len(lines) >= directoryLines-2 || size+len(line) > directoryBytes {
				left++
				continue
			}
			lines, size = append(lines, line), size+len(line)+1
		}
	}
	add(open)
	switch {
	case d.All && len(closed) > 0:
		lines = append(lines, "Closed: a new letter to them is refused until they are open again.")
		add(closed)
	case waiting > 0:
		lines = append(lines, fmt.Sprintf("Closed, a letter waits for them: %d (%s shows them)", waiting, d.words("--all", "all: true")))
	}
	if left > 0 {
		lines = append(lines, fmt.Sprintf("%d more are left out; %s narrows it.", left, d.words("birdie directory QUERY", "query")))
	}
	return strings.Join(lines, "\n")
}

func (d Directory) words(command, tools string) string {
	return Board{Tools: d.Tools}.words(command, tools)
}

// searchable is an entry with the texts a query looks in.
type searchable struct {
	entry
	texts []string
}

func (s searchable) contains(query string) bool {
	query = strings.ToLower(query)
	return slices.ContainsFunc(s.texts, func(text string) bool { return strings.Contains(strings.ToLower(text), query) })
}

// entries are the readers of agent a.
func (d Directory) entries(a bus.Agent) []searchable {
	var out []searchable
	running := 0
	for _, s := range a.Sessions {
		if s.Running {
			running++
		}
	}
	for _, s := range a.Sessions {
		if a.Name == d.Self.Agent && s.ID == d.Self.Session {
			continue
		}
		// An agent with one session, which takes the letters for the agent
		// alone, goes by the agent's name.
		alone := s.Running && s.Default && running == 1 && s.GivenName == ""
		e := d.entry(a, alone, s.ID)
		if e.address = a.Name; !alone {
			e.address = sessionAddress(a, s)
		}
		if s.About != "" {
			e.parts = append(e.parts, OfItself(s.About))
		}
		e.texts = append(e.texts, e.address, s.Name, s.GivenName, s.About, filepath.Base(s.Cwd))
		e.closed, e.held = !s.Running, s.Held
		e.parts = append(e.parts, d.state(s)+letters(s.Held))
		out = append(out, e)
	}
	if running > 0 || a.Name == d.Self.Agent {
		return out
	}
	state := "gets letters at once"
	if a.Delivery == bus.DeliveryPull {
		if picks := a.PicksSession; picks != nil && !*picks || picks == nil && !bus.PicksSession(a) {
			return out // it takes letters only for a session that runs
		}
		state = "answers when it looks"
	}
	e := d.entry(a, true, "")
	e.address, e.texts = a.Name, append(e.texts, a.Name)
	e.parts = append(e.parts, state+letters(a.Held))
	return append(out, e)
}

// entry starts the line of a's session id, or of a itself if alone: its roles
// and what the owner says it is for.
func (d Directory) entry(a bus.Agent, alone bool, session string) searchable {
	e := searchable{entry: entry{group: 2}, texts: []string{a.Label}}
	var names, abouts []string
	for _, r := range d.Roles {
		if r.Agent == a.Name && r.Session == session {
			names = append(names, "@"+r.Name)
			if r.About != "" {
				abouts = append(abouts, plain(r.About))
			}
		}
	}
	description := Clip(plain(a.Description), maxDescription)
	if a.Name == "me" {
		description = "the user" // its own text says "You", which a reading agent would take for itself
	}
	if alone {
		e.group = 1
		if description != "" && len(abouts) == 0 {
			abouts = []string{description}
		}
		e.texts = append(e.texts, a.Description, description)
	}
	if len(names) > 0 {
		e.group = 0
		e.parts = append(e.parts, strings.Join(names, " "))
	}
	e.parts = append(e.parts, abouts...)
	e.texts = append(e.texts, e.parts...)
	return e
}

// sessionAddress is the shortest address that reaches only s: by name while no
// other running session has it, else with the whole id (see bus.Session.Address).
func sessionAddress(a bus.Agent, s bus.Session) string {
	name := cmp.Or(s.GivenName, s.Name)
	if name == "" {
		return a.Name + "/" + s.ID
	}
	shared := slices.ContainsFunc(a.Sessions, func(o bus.Session) bool {
		return o.ID != s.ID && (o.ID == name || o.Running && (o.Name == name || o.GivenName == name))
	})
	if shared || !s.Running {
		return a.Name + "/" + name + "#" + s.ID
	}
	return a.Name + "/" + name
}

// state says in plain words whether s reads a letter soon.
func (d Directory) state(s bus.Session) string {
	switch {
	case !s.Running:
		return "closed " + Ago(d.Now, s.StoppedAt())
	case s.HoldUntil.After(d.Now):
		return "holds its inbox until " + s.HoldUntil.Local().Format("15:04")
	case s.Tier == bus.TierPull:
		return "answers when it looks"
	case s.State == bus.StateBusy:
		return "working"
	case s.State == bus.StateWaiting:
		return "waits for its user"
	case !s.Warm:
		idle := d.Now.Sub(s.ActiveAt)
		asleep := fmt.Sprintf("%d min", idle/time.Minute)
		if idle >= time.Hour {
			asleep = fmt.Sprintf("%d h", idle/time.Hour)
		}
		return "asleep for " + asleep + ", a letter costs it a cold start"
	case s.Tier == bus.TierTurn:
		return "reads at its next step"
	case s.State == bus.StateIdle:
		return "free"
	}
	return "running" // its agent doesn't say whether it works
}

func letters(held int) string {
	switch held {
	case 0:
		return ""
	case 1:
		return ", 1 letter waits"
	}
	return fmt.Sprintf(", %d letters wait", held)
}

// OfItself shows what a session says of itself as its own words. As a code
// span, no link in it works where the reader's client renders Markdown.
func OfItself(about string) string {
	return "says of itself: `" + strings.ReplaceAll(plain(about), "`", "'") + "`"
}

var untag = strings.NewReplacer("<birdie-message", "<_birdie-message", "</birdie-message", "</_birdie-message")

// plain is a text somebody wrote, on one line, without control or invisible
// characters and without birdie's own tag.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	return untag.Replace(strings.Join(strings.Fields(s), " "))
}
