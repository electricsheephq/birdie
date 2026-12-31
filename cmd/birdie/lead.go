package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func leadCmd(ctx context.Context, args []string, out io.Writer, now time.Time) error {
	const usage = `usage: birdie lead show | set AGENT [--keeps "a; b; c"] | clear (each accepts --db PATH)`
	if len(args) == 0 {
		return errors.New(usage)
	}
	action := args[0]
	fs := flag.NewFlagSet("lead "+action, flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	keeps := bus.DefaultLeadKeeps
	if action == "set" {
		fs.StringVar(&keeps, "keeps", keeps, "decisions the owner keeps, separated by semicolons")
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	var value string
	switch action {
	case "show", "clear":
		if len(pos) != 0 {
			return errors.New(usage)
		}
	case "set":
		if len(pos) != 1 {
			return errors.New(usage)
		}
		if !bus.ValidName(pos[0]) {
			return fmt.Errorf("%q cannot be a lead agent; use a registered agent name", pos[0])
		}
		cfg := bus.LeadConfig{Agent: pos[0], Since: now.Local().Format(time.DateOnly), Keeps: strings.Split(keeps, ";")}
		raw, _ := json.Marshal(cfg)
		normalized, err := bus.ReadLeadConfig(string(raw), nil)
		if err != nil {
			return err
		}
		raw, _ = json.Marshal(normalized)
		value = string(raw)
	default:
		return errors.New(usage)
	}

	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	if action == "show" {
		raw, readErr := st.GetState(ctx, bus.LeadKey)
		cfg, err := bus.ReadLeadConfig(raw, readErr)
		if err != nil {
			return err
		}
		if cfg == nil {
			_, err := fmt.Fprintln(out, "No lead is set.")
			return err
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(cfg)
	}
	if action == "set" {
		set, err := st.SetLead(ctx, pos[0], value)
		if err != nil {
			return err
		}
		if !set {
			agent, err := st.GetAgent(ctx, pos[0])
			if errors.Is(err, bus.ErrNotFound) {
				return fmt.Errorf("unknown agent %q; register it before naming it lead", pos[0])
			}
			if err != nil {
				return err
			}
			return fmt.Errorf("could not name %q as lead; the agent must fetch its own mail (delivery: %s)", pos[0], agent.Delivery)
		}
		_, err = fmt.Fprintf(out, "Lead set to %s.\n", pos[0])
		return err
	}
	if err := st.SetState(ctx, bus.LeadKey, ""); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Lead cleared.")
	return err
}
