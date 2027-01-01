package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

// bundleCmd sets in the database, so only on this machine, which chats get their letters together.
// No other list shows it. The daemon reads it at each claim.
func bundleCmd(ctx context.Context, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("bundle", flag.ContinueOnError)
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
	if len(pos) > 0 {
		value := ""
		if strings.Join(pos, " ") != "off" {
			if value, err = b.BundleSetting(ctx, pos); err != nil {
				return fmt.Errorf("%w (usage: birdie bundle [ENTRY=10m ... | off] [--db PATH], where ENTRY is a role or one chat's address, such as AGENT#SESSION-ID)", err)
			}
		}
		if err := st.SetState(ctx, bus.BundleKey, value); err != nil {
			return err
		}
	}
	list, err := b.Bundles(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(w, "Off: every chat gets its letters as they come. To let a busy chat get them together: birdie bundle ROLE=10m, or AGENT#SESSION-ID=10m")
		return nil
	}
	fmt.Fprintln(w, "These chats get their letters together, once the oldest one waiting is this old:")
	for _, e := range list {
		s, err := b.Session(ctx, e.Agent, e.Session)
		if err != nil && !errors.Is(err, bus.ErrNotFound) {
			return err
		}
		who := roleAddress(bus.Role{Agent: e.Agent, Session: e.Session, SessionName: s.Name})
		if e.Role != "" {
			who = "@" + e.Role + " (" + cmp.Or(who, "nobody") + ")"
		}
		switch {
		case e.Session == "":
			who += ". Without effect now: no chat holds this role"
		case !s.Live(time.Now()):
			who += ". Without effect now: it isn't running"
		case e.After > 0 && (s.PullOnly || s.Tier != bus.TierPush):
			who += ". Without effect now: birdie doesn't push letters into it"
		case e.After == 0:
			who += ". It gets its own letters as they come; its p1 to the others waits only for their turn to end"
		}
		fmt.Fprintf(w, "- %s: %s\n", e.Typed, who)
	}
	fmt.Fprintln(w, "A p0 goes at once and takes along what waits. So does a p1 from one of these chats to another, as soon as no turn runs. 29,000 characters go before their time. Your letters, birdie's own, and those with a near deadline go at once, too.")
	return nil
}
