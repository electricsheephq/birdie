package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func decisionsCmd(ctx context.Context, args []string, out io.Writer, now time.Time) error {
	usage := "usage: birdie decisions mode [off|warn|enforce] | config [show|set KEY VALUE] | report [--days N]"
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	action := args[0]
	fs := flag.NewFlagSet("decisions "+action, flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "SQLite database path")
	days := 7
	if action == "report" {
		fs.IntVar(&days, "days", days, "number of UTC dates including today")
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	log := slog.Default()
	var key, value string
	switch action {
	case "report":
		if len(pos) != 0 || days < 1 {
			return fmt.Errorf("usage: birdie decisions report [--days N], with N a positive integer")
		}
		return decisionsReport(ctx, *db, days, out, now, log)
	case "mode":
		if len(pos) > 1 {
			return fmt.Errorf("%s", usage)
		}
		if len(pos) == 1 {
			key, value = "mode", pos[0]
		}
	case "config":
		switch {
		case len(pos) == 0 || len(pos) == 1 && pos[0] == "show":
		case len(pos) == 3 && pos[0] == "set" && pos[1] != "":
			key, value = pos[1], pos[2]
		default:
			return fmt.Errorf("%s", usage)
		}
	default:
		return fmt.Errorf("%s", usage)
	}

	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	var cfg bus.DecisionFormConfig
	if key == "" {
		raw, err := st.GetState(ctx, bus.DecisionFormKey)
		cfg = bus.ReadDecisionFormConfig(raw, err, log)
	} else if cfg, err = st.UpdateDecisionFormConfig(ctx, key, value, log); err != nil {
		return err
	}
	if action == "mode" {
		_, err := fmt.Fprintln(out, cfg.Mode)
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(cfg)
}

func decisionsReport(ctx context.Context, path string, days int, out io.Writer, now time.Time, log *slog.Logger) error {
	today := now.UTC().Truncate(24 * time.Hour)
	since := today.AddDate(0, 0, 1-days)
	report, err := store.ReadDecisionFormReport(ctx, path, since, now, log)
	if err != nil {
		return fmt.Errorf("read decision report: %w", err)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Decisions to owners, %s through %s (UTC)\n", since.Format(time.DateOnly), today.Format(time.DateOnly))
	if len(report) == 0 {
		fmt.Fprintln(&text, "No decisions in this period.")
	}
	for _, day := range report {
		rate := func(n int) string {
			return fmt.Sprintf("%d (%.1f%%)", n, 100*float64(n)/float64(day.Total))
		}
		fmt.Fprintf(&text, "%s  total %d  ok %s  lint %s  incomplete %s  unchecked %s\n",
			day.Date, day.Total, rate(day.OK), rate(day.Lint), rate(day.Incomplete), rate(day.Total-day.OK-day.Lint-day.Incomplete))
		if len(day.Missing) != 0 {
			fields := slices.SortedFunc(maps.Keys(day.Missing), func(a, b string) int {
				if n := cmp.Compare(day.Missing[b], day.Missing[a]); n != 0 {
					return n
				}
				return cmp.Compare(a, b)
			})
			items := make([]string, 0, min(len(fields), 5))
			for _, field := range fields[:min(len(fields), 5)] {
				items = append(items, fmt.Sprintf("%s (%d)", field, day.Missing[field]))
			}
			fmt.Fprintf(&text, "  most missing: %s\n", strings.Join(items, ", "))
		}
	}
	_, err = io.WriteString(out, text.String())
	return err
}
