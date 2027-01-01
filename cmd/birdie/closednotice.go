package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"birdie/internal/bus"
	"birdie/internal/store"
)

// closedNoticeCmd sets in the database, so only on this machine, whom birdie
// tells about closed sessions and refused letters. The daemon reads it at its next check.
func closedNoticeCmd(ctx context.Context, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("closed-notice", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	b := bus.New(st, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	roles, err := b.Roles(ctx, bus.Agent{})
	if err != nil {
		return err
	}
	find := func(name string) *bus.Role {
		if i := slices.IndexFunc(roles, func(r bus.Role) bool { return r.Name == name }); i >= 0 {
			return &roles[i]
		}
		return nil
	}
	if len(pos) > 0 {
		value := strings.Join(pos, " ")
		if value == "off" {
			value = ""
		} else {
			list, err := bus.ParseClosedNotice(pos)
			if err != nil {
				return fmt.Errorf("%w (usage: birdie closed-notice [ROLE=15m ... | off] [--db PATH])", err)
			}
			for _, n := range list {
				if r := find(n.Role); r == nil {
					return fmt.Errorf("there is no role @%s; birdie board roles lists them, and birdie role set NAME ADDRESS adds one", n.Role)
				} else if r.Session == "" {
					return fmt.Errorf("@%s is held by %s, which birdie doesn't start for its own notices; choose a role that a session holds", n.Role, r.Agent)
				}
			}
		}
		if err := st.SetState(ctx, bus.ClosedNoticeKey, value); err != nil {
			return err
		}
	}
	list, err := b.ClosedNotices(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(w, "Off: birdie tells nobody when a session that holds a role is closed and somebody wants it, or when no session of an agent takes a letter. To turn it on: birdie closed-notice ROLE=15m")
		return nil
	}
	fmt.Fprintln(w, "When a session that holds a role is closed and somebody wants it, or no session of an agent takes a letter, birdie tells:")
	told := false
	for i, n := range list {
		who, here := "nobody holds this role now", false
		if r := find(n.Role); r != nil {
			who, here = roleAddress(*r), r.Here && r.Session != ""
			if !r.Here {
				who += ", not running now"
			} else if !here {
				who += ", which birdie doesn't start for its own notices"
			}
		}
		if !here && i < len(list)-1 {
			who += ", so the next one is told instead"
		}
		told = told || here
		fmt.Fprintf(w, "- after %s: @%s (%s)\n", n.Typed, n.Role, who)
	}
	if told {
		fmt.Fprintln(w, "While none of them is running, birdie tells nobody.")
	} else {
		fmt.Fprintln(w, "None of them is running now, so birdie tells nobody until one is back.")
	}
	if len(list) == 1 {
		fmt.Fprintf(w, "Better choose a second role, with a longer time, for when the first one is closed: birdie closed-notice %s=%s ROLE=TIME\n", list[0].Role, list[0].Typed)
	}
	return nil
}
