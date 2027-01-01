package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"birdie/internal/bus"
	"birdie/internal/show"
	"birdie/internal/store"
)

// directoryCmd prints what list_agents answers, for the person at this machine.
func directoryCmd(ctx context.Context, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("directory", flag.ContinueOnError)
	all := fs.Bool("all", false, "also the sessions that closed in the last day")
	db := fs.String("db", defaultDB(), "SQLite database path")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("usage: birdie directory [QUERY] [--all] [--db PATH] (put a query of several words in quotes)")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	b := bus.New(st, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	list := b.Agents
	if *all {
		list = b.AgentsWithClosedSessions
	}
	d := show.Directory{All: *all, Now: time.Now()}
	if len(pos) == 1 {
		d.Query = pos[0]
	}
	if d.Agents, err = list(ctx); err != nil {
		return err
	}
	if d.Roles, err = b.Roles(ctx, bus.Agent{}); err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, d.Text())
	return err
}
