package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/show"
	"birdie/internal/store"
)

const boardUsage = `usage:
  birdie board [--repo R] [--issue N] [--owner ROLE] [--state S] [--all]
  birdie board search WORDS
  birdie board show N [--all]
  birdie board open --title T --done-when T --owner ROLE [card flags]
  birdie board set N [card flags]
  birdie board post N TEXT [--priority p1] [--answers MSG_ID]
  birdie board decide N TEXT [--target T] [--conditions T] [--not-approved T] [--replaces D]
  birdie board decide N --message MSG_ID [--replaces D]
     the whole message becomes readable for every agent on the board
  birdie board roles
card flags: --state ready|running|waiting|done|dropped --stands T --next T --waits-for T (repeatable) --target T
  --link KIND=ADDRESS (repeatable) --owner ROLE --title T --done-when T
a text that starts with a dash needs -- before it`

// boardCmd talks to the daemon only. It never opens the database.
func boardCmd(ctx context.Context, args []string, w io.Writer) error {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("board "+sub, flag.ContinueOnError)
	session := fs.String("session", "", "session id to act as (default: the Claude Code or Codex session this runs in)")
	switch sub {
	case "list":
		var f bus.BoardFilter
		fs.StringVar(&f.Repo, "repo", "", "only this repository (owner/name)")
		fs.StringVar(&f.Issue, "issue", "", "only jobs that link this issue or pull request (N or owner/name#N)")
		fs.StringVar(&f.Owner, "owner", "", "only jobs this role owns")
		fs.StringVar(&f.State, "state", "", "only this state")
		fs.BoolVar(&f.All, "all", false, "also done and dropped jobs")
		c, _, pos, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return errors.New(boardUsage)
		}
		list, err := c.Board(ctx, f)
		if err != nil {
			return err
		}
		show.Board{Now: time.Now()}.List(w, list, f)
		return nil
	case "search":
		c, _, pos, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		if len(pos) == 0 {
			return errors.New(boardUsage)
		}
		found, err := c.SearchBoard(ctx, strings.Join(pos, " "))
		if err != nil {
			return err
		}
		boardText(ctx, c).Search(w, found)
		return nil
	case "show":
		all := fs.Bool("all", false, "every post, not only the latest")
		c, _, pos, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		number, rest, err := jobArg(pos)
		if err != nil || len(rest) > 0 {
			return errors.New(boardUsage)
		}
		card, err := c.JobCard(ctx, number, *all)
		if err != nil {
			return err
		}
		boardText(ctx, c).Card(w, card)
		return nil
	case "roles":
		c, _, _, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		roles, err := c.Roles(ctx)
		if err != nil {
			return err
		}
		printRoles(w, roles, time.Now())
		return nil
	case "open", "set":
		in := cardFlags(fs)
		c, name, pos, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		if sub == "open" {
			if len(pos) > 0 {
				return errors.New(boardUsage)
			}
			note, err := useSession(ctx, c, name, *session)
			if err != nil {
				return err
			}
			res, err := c.OpenJob(ctx, *in)
			if err != nil {
				return err
			}
			show.Board{}.Opened(w, res, note)
			return nil
		}
		number, rest, err := jobArg(pos)
		if err != nil || len(rest) > 0 {
			return errors.New(boardUsage)
		}
		note, err := useSession(ctx, c, name, *session)
		if err != nil {
			return err
		}
		res, err := c.SetJob(ctx, number, *in)
		if err != nil {
			return withSessionNote(err, note)
		}
		show.Board{}.Changed(w, res, note)
		return nil
	case "post":
		priority := fs.String("priority", "p3", "how a tagged role is rung: p3 or p1")
		answers := fs.String("answers", "", "the message from the board that this answers; the post goes back as the reply")
		c, name, pos, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		number, text, err := jobArg(pos)
		if err != nil || len(text) == 0 {
			return errors.New(boardUsage)
		}
		note, err := useSession(ctx, c, name, *session)
		if err != nil {
			return err
		}
		in := bus.PostInput{Text: strings.Join(text, " "), Priority: *priority, Answers: *answers}
		res, err := c.PostToJob(ctx, number, in)
		if err != nil && *answers != "" {
			return withSessionNote(err, note) // the message came to a session
		} else if err != nil {
			return err
		}
		show.Board{}.Posted(w, in, res, note)
		return nil
	case "decide":
		var in bus.DecisionInput
		fs.StringVar(&in.Target, "target", "", "what it is about (repo@sha, PR, version)")
		fs.StringVar(&in.Conditions, "conditions", "", "what must hold")
		fs.StringVar(&in.NotApproved, "not-approved", "", "what it leaves out")
		fs.StringVar(&in.MessageID, "message", "", "record this birdie message as its sender's decision, instead of a text; the whole message becomes readable for every agent on the board")
		fs.Func("replaces", "the decision this one replaces, such as D7", func(s string) error {
			n, err := strconv.ParseInt(strings.TrimPrefix(strings.ToUpper(s), "D"), 10, 64)
			if err != nil || n <= 0 {
				return errors.New("want a decision's number, such as D7")
			}
			in.Replaces = &n
			return nil
		})
		c, name, pos, err := boardClient(fs, args)
		if err != nil {
			return err
		}
		number, text, err := jobArg(pos)
		if err != nil || (len(text) == 0 && in.MessageID == "") {
			return errors.New(boardUsage)
		}
		note, err := useSession(ctx, c, name, *session)
		if err != nil {
			return err
		}
		in.Text = strings.Join(text, " ")
		res, err := c.Decide(ctx, number, in)
		if err != nil {
			return err
		}
		boardText(ctx, c).Decided(w, res, note)
		return nil
	}
	return errors.New(boardUsage)
}

func boardText(ctx context.Context, c *client.Client) show.Board {
	return show.Board{Sessions: agentLabels(ctx, c).sessions, Now: time.Now()}
}

func cardFlags(fs *flag.FlagSet) *bus.CardInput {
	in := &bus.CardInput{}
	for _, f := range []struct {
		name, usage string
		field       **string
	}{
		{"title", "what the job is (100 characters)", &in.Title},
		{"done-when", "how to tell that it is done (300)", &in.DoneWhen},
		{"owner", "the role that owns it", &in.Owner},
		{"state", "ready, running, waiting, done (needs --link result=ADDRESS) or dropped", &in.State},
		{"stands", "how it stands now (500)", &in.Stands},
		{"next", "the next step (200)", &in.Next},
		{"target", "what it is about: owner/name, a PR, a version (200)", &in.Target},
	} {
		fs.Func(f.name, f.usage, func(s string) error {
			*f.field = &s
			return nil
		})
	}
	fs.Func("waits-for", "what it waits for (repeatable; replaces the list, \"\" clears it)", func(s string) error {
		if in.WaitsFor == nil {
			in.WaitsFor = &[]string{}
		}
		*in.WaitsFor = append(*in.WaitsFor, s)
		return nil
	})
	fs.Func("link", "KIND=ADDRESS to add, an https:// URL or absolute path (repeatable; KIND= removes that kind)", func(s string) error {
		kind, address, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("want KIND=ADDRESS, such as result=https://example.com/report")
		}
		in.Links = append(in.Links, bus.JobLink{Kind: kind, Address: address})
		return nil
	})
	return in
}

func jobArg(pos []string) (int64, []string, error) {
	if len(pos) == 0 {
		return 0, nil, errors.New("no job number")
	}
	n, err := strconv.ParseInt(pos[0], 10, 64)
	return n, pos[1:], err
}

// shellSessions are the sessions that the environment names, by the agent whose
// program sets the variable. Both are set when one agent started the other.
func shellSessions() (agents, ids []string) {
	for _, v := range [][2]string{{"claude", "CLAUDE_CODE_SESSION_ID"}, {"codex", "CODEX_THREAD_ID"}} {
		if id := os.Getenv(v[1]); id != "" {
			agents, ids = append(agents, v[0]), append(ids, id)
		}
	}
	return agents, ids
}

func boardClient(fs *flag.FlagSet, args []string) (*client.Client, string, []string, error) {
	name := os.Getenv("BIRDIE_NAME")
	agents, _ := shellSessions()
	if name == "" && len(agents) == 1 {
		name = agents[0]
	}
	c, as, pos, err := agentClientAs(fs, args, name)
	if err != nil && as == "" && len(agents) > 1 {
		return nil, "", nil, fmt.Errorf("%w; this shell belongs to %s, so birdie can't tell which one is asking", err, strings.Join(agents, " and "))
	}
	return c, as, pos, err
}

// useSession makes c act for the session given, or else for the one in the
// environment if birdie knows it. Otherwise it says what to add.
func useSession(ctx context.Context, c *client.Client, name, session string) (note string, err error) {
	if session != "" {
		c.SetSession(session)
		return "", nil
	}
	if _, ids := shellSessions(); len(ids) > 0 {
		agents, err := c.Agents(ctx)
		if err != nil {
			return "", err
		}
		for _, a := range agents {
			for _, s := range a.Sessions {
				if a.Name == name && s.Running && slices.Contains(ids, s.ID) {
					c.SetSession(s.ID)
					return "", nil
				}
			}
		}
	}
	return fmt.Sprintf("birdie doesn't know which %s session this is; add --session ID (birdie session list shows them)", name), nil
}

func withSessionNote(err error, note string) error {
	if note == "" {
		return err
	}
	return fmt.Errorf("%w\n%s", err, note)
}

func printRoles(w io.Writer, roles []bus.Role, now time.Time) {
	if len(roles) == 0 {
		fmt.Fprintln(w, "No roles yet. On this machine: birdie role set NAME ADDRESS")
		return
	}
	for _, r := range roles {
		about := ""
		if r.About != "" {
			about = " · " + printable(r.About, false)
		}
		fmt.Fprintf(w, "@%s · %s · %s · set %s%s\n", r.Name, roleAddress(r), show.HereOrAway(r), ago(now, r.SetAt), about)
	}
}

func roleAddress(r bus.Role) string {
	addr := bus.Address{Agent: r.Agent, Session: r.Session}
	if r.SessionName != "" {
		addr.Session, addr.ID = r.SessionName, r.Session
	}
	return addr.String()
}

// roleCmd lists and changes the roles in the database, so only this machine can.
func roleCmd(ctx context.Context, args []string, w io.Writer) error {
	usage := errors.New("usage: birdie role [set NAME ADDRESS [--about TEXT] | rm NAME] [--db PATH] (without set or rm it lists them)")
	fs := flag.NewFlagSet("role", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	fs.String("about", "", "what the role is for, up to 120 characters (without it, the text there is stays)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	var about []string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "about" {
			about = []string{f.Value.String()}
		}
	})
	if !(len(pos) == 3 && pos[0] == "set") && (len(about) > 0 || len(pos) > 0 && !(len(pos) == 2 && pos[0] == "rm")) {
		return usage
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	b := bus.New(st, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if len(pos) == 0 {
		roles, err := b.Roles(ctx, bus.Agent{})
		if err != nil {
			return err
		}
		printRoles(w, roles, time.Now())
		return nil
	}
	if pos[0] == "rm" {
		if err := b.RemoveRole(ctx, pos[1]); err != nil {
			return err
		}
		fmt.Fprintf(w, "removed @%s\n", strings.TrimPrefix(pos[1], "@"))
		return nil
	}
	r, err := b.SetRole(ctx, pos[1], pos[2], about...)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "@%s is held by %s. Only this session is rung for it; a new session needs a new birdie role set\n", r.Name, roleAddress(r))
	if r.About != "" {
		fmt.Fprintf(w, "The directory says what it is for: %s\n", printable(r.About, false))
	}
	agents, err := b.Agents(ctx)
	if err != nil {
		return err
	}
	for _, a := range agents {
		for _, s := range a.Sessions {
			if s.Running && (a.Name != r.Agent || s.ID != r.Session) && (strings.EqualFold(s.Name, r.Name) || strings.EqualFold(s.GivenName, r.Name)) {
				fmt.Fprintf(w, "Warning: %s is called %s too, but doesn't hold the role; a letter to it doesn't reach the holder\n", s.Address, r.Name)
			}
		}
	}
	return nil
}
