package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func kindsCmd(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("kinds", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	action := "show"
	if len(pos) == 1 {
		action = pos[0]
	}
	if len(pos) > 1 || (action != "show" && action != "shadow" && action != "off") {
		return errors.New("usage: birdie kinds [show|shadow|off] [--db PATH]")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	mode := action
	if action == "show" {
		mode, err = st.GetState(ctx, bus.KindsModeKey)
		if err != nil && !errors.Is(err, bus.ErrNotFound) {
			return err
		}
		if mode != "off" {
			mode = "shadow"
		}
	} else if err := st.SetState(ctx, bus.KindsModeKey, mode); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, mode)
	return err
}
