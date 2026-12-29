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
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

// threadCmd shows every message in a thread and how far each one got.
func threadCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("thread", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	full := fs.Bool("full", false, "show each message in full")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: birdie thread THREAD_ID|MSG_ID [--full]")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	msgs, err := st.TrackThread(ctx, pos[0])
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		m, err := st.GetMessage(ctx, pos[0])
		if errors.Is(err, bus.ErrNotFound) {
			return fmt.Errorf("no thread or message %q", pos[0])
		} else if err != nil {
			return err
		}
		if msgs, err = st.TrackThread(ctx, m.ThreadID); err != nil {
			return err
		}
	}
	agents, err := bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil))).AgentsWithRecentSessions(ctx)
	if err != nil {
		return err
	}
	raw, readErr := st.GetState(ctx, bus.LeadKey)
	lead, _ := bus.ReadLeadConfig(raw, readErr)
	for i := range msgs {
		msgs[i].Lead = lead.Mark(msgs[i].Message)
	}
	printThread(os.Stdout, agents, msgs, *full, time.Now())
	return nil
}

func printThread(w io.Writer, agents []bus.Agent, msgs []store.Tracked, full bool, now time.Time) {
	labels, kinds := labelSessions(agents), deliveryKinds(agents)
	var who []string
	for _, m := range msgs {
		for _, name := range []string{m.From, m.To} {
			if !slices.Contains(who, name) {
				who = append(who, name)
			}
		}
	}
	names := make([]string, len(who))
	for i, name := range who {
		names[i] = labels.agent(name)
	}
	fmt.Fprintf(w, "Thread %s: %d %s between %s.\n", printable(msgs[0].ThreadID, false), len(msgs), plural(len(msgs), "message", "messages"), joinAnd(names))
	plain := make([]bus.Message, len(msgs))
	for i, m := range msgs {
		plain[i] = m.Message
	}
	if bus.ThreadStatus(plain) == bus.ThreadAwaitingClarification {
		fmt.Fprintf(w, "Awaiting clarification: the latest reply asks the agent that started this thread questions before acting (%s).\n", bus.ClarifyMarker)
	}
	cut := false
	for _, m := range msgs {
		fmt.Fprintf(w, "\n── %s  %s  %s → %s\n", m.ID, m.CreatedAt.Local().Format(time.DateTime), labels.of(m.From, m.FromSession), labels.of(m.To, m.ToSession))
		fmt.Fprintf(w, "   Status: %s\n", progress(m, kinds[m.To], labels, now))
		if kind := m.KindLabel(); kind != "" {
			fmt.Fprintf(w, "   Kind: %s\n", printable(kind, false))
		}
		text := printable(strings.TrimSpace(m.Content), true)
		if !full {
			var clipped bool
			if text, clipped = clipLines(text, 6, 500); clipped {
				cut = true
			}
		}
		for line := range strings.Lines(text) {
			fmt.Fprintf(w, "   %s", line)
		}
		if note := m.LeadNote(); note != "" {
			fmt.Fprintf(w, "\n   %s", printable(note, false))
		}
		fmt.Fprintln(w)
	}
	if cut {
		fmt.Fprintf(w, "\nSome messages were cut short. To see them in full: birdie thread %s --full\n", printable(msgs[0].ThreadID, false))
	}
}

// progress says how far a message has got. kind is its recipient's delivery.
func progress(m store.Tracked, kind string, labels sessionLabels, now time.Time) string {
	taker := ""
	if m.TakenBy != "" {
		taker = labels.of(m.To, m.TakenBy)
	}
	switch m.Status {
	case bus.StatusQueued:
		if m.Error == "" {
			return "queued"
		}
		s := fmt.Sprintf("queued; try %d failed %s: %s", m.Attempts, ago(now, m.ErrorAt), errorText(m.Error, 200))
		switch {
		case m.Retry.IsZero():
		case m.Retry.After(now):
			s += "; next try in " + span(m.Retry.Sub(now))
		default:
			s += "; next try is due"
		}
		return s
	case bus.StatusClaimed:
		if kind == "acp" {
			return "being answered"
		}
		if taker != "" {
			return "taken by " + taker + ", not confirmed yet"
		}
		return "taken, not confirmed yet"
	case bus.StatusDelivered, bus.StatusReplied:
		s := "delivered"
		if m.Status == bus.StatusReplied {
			s = "answered; delivered"
		}
		if !m.Delivered.IsZero() {
			s += " after " + span(m.Delivered.Sub(m.CreatedAt))
		}
		if taker != "" {
			s += " to " + taker
		}
		return s
	case bus.StatusFailed:
		return fmt.Sprintf("not delivered: birdie gave up after %d %s: %s", m.Attempts, plural(m.Attempts, "try", "tries"), errorText(m.Error, 200))
	case bus.StatusExpired:
		return "not delivered: expired waiting for its session, which closed"
	}
	return m.Status
}

// sessionLabels names agents by their labels and sessions as "label · name".
type sessionLabels struct {
	agents   map[string]string // agent name to label
	sessions map[string]string // agent/id to session name
}

func labelSessions(agents []bus.Agent) sessionLabels {
	l := sessionLabels{agents: map[string]string{}, sessions: map[string]string{}}
	for _, a := range agents {
		l.agents[a.Name] = a.DisplayName()
		for _, s := range a.Sessions {
			l.sessions[a.Name+"/"+s.ID] = sessionName(s)
		}
	}
	return l
}

// agent is an agent's label, or what its name stands for when it isn't known.
func (l sessionLabels) agent(name string) string {
	if label, ok := l.agents[name]; ok {
		return label
	}
	return printable(bus.LabelOf(name, nil), false)
}

// of names one of agent's sessions, or the agent itself when id is empty.
func (l sessionLabels) of(agent, id string) string {
	if id == "" {
		return l.agent(agent)
	}
	if name, ok := l.sessions[agent+"/"+id]; ok {
		return l.agent(agent) + " · " + name
	}
	if len(id) > 8 {
		id = id[:8]
	}
	return l.agent(agent) + " · " + printable(id, false)
}

func deliveryKinds(agents []bus.Agent) map[string]string {
	kinds := map[string]string{}
	for _, a := range agents {
		kinds[a.Name] = a.Delivery
	}
	return kinds
}

// clipLines shortens text to at most n lines and chars characters.
func clipLines(text string, n, chars int) (string, bool) {
	var b strings.Builder
	lines := 0
	for line := range strings.Lines(text) {
		if lines == n {
			return strings.TrimRight(b.String(), "\n") + " …", true
		}
		b.WriteString(line)
		lines++
	}
	out := b.String()
	if clipped := clip(out, chars); clipped != out {
		return clipped, true
	}
	return out, false
}

func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return "nobody"
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
