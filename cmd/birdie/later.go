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

// laterCmd sets in the database, so only on this machine, whose sessions may
// put a letter to sleep. The daemon reads it at each call.
func laterCmd(ctx context.Context, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("later", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	names, err := parse(fs, args)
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
	set := len(names) > 0
	if !set {
		if names, err = b.LaterRoles(ctx); err != nil {
			return err
		}
	} else if len(names) == 1 && names[0] == "off" {
		names = nil
	}
	text := "These may put a letter to sleep, once they have started or reconnected birdie while they hold the role:\n"
	for i, name := range names {
		names[i] = strings.TrimPrefix(name, "@")
		who := "no session holds this role now"
		if r := slices.IndexFunc(roles, func(r bus.Role) bool { return r.Name == names[i] && r.Session != "" }); r >= 0 {
			who = roleAddress(roles[r])
		} else if set {
			return fmt.Errorf("no session holds a role @%s; birdie board roles lists them (usage: birdie later [ROLE ... | off] [--db PATH])", names[i])
		}
		text += fmt.Sprintf("- @%s (%s)\n", names[i], who)
	}
	if len(names) == 0 {
		text = "Off: no session can put a letter to sleep. Those that sleep already still come back. To turn it on: birdie later ROLE [ROLE ...]\n"
	}
	if set {
		if err := st.SetState(ctx, bus.LaterKey, strings.Join(names, " ")); err != nil {
			return err
		}
	}
	_, err = fmt.Fprint(w, text)
	return err
}
