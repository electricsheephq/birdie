package show

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"birdie/internal/bus"
)

const (
	directoryLines = 60
	// Codex cuts the middle out of an answer over 10,000 bytes (see
	// mcpserver.codexPage), and then nobody would know who is missing.
	directoryBytes = 9000
	addressWidth   = 40 // what comes after longer addresses isn't lined up
	maxDescription = 120
	maxAway        = 400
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

// entry is one line: a reader, or a closed session.
type entry struct {
	address string
	parts   []string
	state   string
	texts   []string // what a query looks in, besides the address and the parts
	closed  bool
	// later is an agent that gets a letter only when a session of it starts.
	later bool
	held  int
	// group puts holders of a role first, then agents, then other sessions.
	group int
}

// Text is the directory as plain text.
func (d Directory) Text() string {
	d.Query = strings.ToLower(strings.TrimSpace(d.Query))
	var open, closed []entry
	now, waiting := 0, 0
	for _, a := range d.Agents {
		for _, e := range d.entries(a) {
			if !e.closed && !e.later {
				now++
			}
			switch {
			case !d.matches(slices.Concat(e.texts, e.parts, []string{e.address})):
			case !e.closed:
				open = append(open, e)
			default:
				closed = append(closed, e)
				if e.held > 0 {
					waiting++
				}
			}
		}
	}
	slices.SortStableFunc(open, func(x, y entry) int { return x.group - y.group })
	slices.SortStableFunc(closed, func(x, y entry) int { return min(y.held, 1) - min(x.held, 1) })

	head := d.self()
	if len(open) > 0 {
		head += "Write to the address on the left. "
	}
	head += fmt.Sprintf("%d can be reached now", now)
	if d.Query != "" {
		head += fmt.Sprintf("; lines that match `%s`: %d", strings.ReplaceAll(bus.Plain(d.Query), "`", "'"), len(open))
	}
	lines, size := []string{head + "."}, len(head)
	width := 0
	for _, e := range slices.Concat(open, closed) {
		width = max(width, min(len(e.address), addressWidth))
	}
	left := 0
	add := func(entries []entry) {
		for _, e := range entries {
			line := fmt.Sprintf("%-*s  %s", width, e.address, strings.Join(append(e.parts, e.state), " · "))
			// Three lines stay free: for the closed ones, what is left out, and the roles.
			if left > 0 || len(lines) >= directoryLines-3 || size+len(line) > directoryBytes {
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
	var away []string
	for _, r := range d.Roles {
		if !r.Here && d.matches([]string{"@" + r.Name, r.About, r.Agent + "/" + r.SessionName + "#" + r.Session}) {
			away = append(away, "@"+r.Name)
		}
	}
	if len(away) > 0 {
		lines = append(lines, "Not open now: "+Clip(strings.Join(away, ", "), maxAway))
	}
	return strings.Join(lines, "\n")
}

func (d Directory) words(command, tools string) string {
	return Board{Tools: d.Tools}.words(command, tools)
}

func (d Directory) matches(texts []string) bool {
	return slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(strings.ToLower(text), d.Query) })
}

// self tells whoever asks its own address.
func (d Directory) self() string {
	address := d.Self.Agent
	if d.Self.Session != "" {
		address = "" // unless birdie knows the session
		for _, a := range d.Agents {
			for _, s := range a.Sessions {
				if a.Name == d.Self.Agent && s.ID == d.Self.Session {
					address = sessionAddress(s)
				}
			}
		}
	}
	if address == "" {
		return ""
	}
	return "You are " + address + ". "
}

// entries are the readers of agent a.
func (d Directory) entries(a bus.Agent) []entry {
	var out []entry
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
		e := entry{address: sessionAddress(s), closed: !s.Running, held: s.Held, group: 2,
			texts: []string{a.Label, a.Description, s.Name, s.Address, s.ID, filepath.Base(s.Cwd)}}
		if s.GivenName != "" {
			e.parts = append(e.parts, s.GivenName)
		}
		told := d.addRoles(&e, a.Name, s.ID)
		if s.About != "" {
			e.parts = append(e.parts, OfItself(s.About))
		} else if !told && s.Running && (s.Default || running == 1) {
			e.addDescription(a)
		}
		e.state = d.state(s) + letters(s.Held)
		out = append(out, e)
	}
	if running > 0 || a.Name == d.Self.Agent {
		return out
	}
	e := entry{address: a.Name, group: 1, texts: []string{a.Label, a.Description}}
	e.state = "gets letters at once"
	if a.Delivery == bus.DeliveryPull {
		if picks := a.PicksSession; picks != nil && !*picks || picks == nil && !bus.PicksSession(a) {
			return out // it takes letters only for a session that runs
		}
		e.later, e.state = true, "no open session; gets it when it next checks or starts"
		if a.PicksSession == nil { // an older daemon doesn't say whether it takes letters then
			e.state = "no open session; may take no letters now"
		}
	}
	if !d.addRoles(&e, a.Name, "") {
		e.addDescription(a)
	}
	e.state += letters(a.Held)
	return append(out, e)
}

// addRoles adds the roles that agent's session holds, and reports whether the
// owner says what one of them is for.
func (d Directory) addRoles(e *entry, agent, session string) bool {
	var names, abouts []string
	for _, r := range d.Roles {
		if r.Agent == agent && r.Session == session {
			names = append(names, "@"+r.Name)
			if r.About != "" {
				abouts = append(abouts, bus.Plain(r.About))
			}
		}
	}
	if len(names) > 0 {
		e.group = 0
		e.parts = append(append(e.parts, strings.Join(names, " ")), abouts...)
	}
	return len(abouts) > 0
}

// addDescription adds what the owner says agent a is for.
func (e *entry) addDescription(a bus.Agent) {
	text := Clip(bus.Plain(a.Description), maxDescription)
	if a.Name == "me" {
		text = "the user" // its own text says "You", which a reading agent would take for itself
	}
	if text != "" {
		e.parts = append(e.parts, text)
	}
}

// sessionAddress names one session for good. An older daemon gives only the
// address with the whole id.
func sessionAddress(s bus.Session) string { return cmp.Or(s.ShortAddress, s.Address) }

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
	case s.Tier == bus.TierTurn:
		return "sees it at its next tool call or end of turn; if idle, it waits for its user"
	case !s.Warm:
		idle := d.Now.Sub(s.ActiveAt)
		asleep := fmt.Sprintf("%d min", idle/time.Minute)
		if idle >= time.Hour {
			asleep = fmt.Sprintf("%d h", idle/time.Hour)
		}
		return "asleep for " + asleep + ", a letter costs it a cold start"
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
// Bus.Introduce cleaned the text.
func OfItself(about string) string { return "says of itself: `" + about + "`" }
