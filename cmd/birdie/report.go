package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/template"
	"time"

	"birdie/internal/store"
)

const reportUsage = "birdie report [--db PATH] [--to AGENT] [--since T] [--until T] [--json] [--out FILE]"

// reportCmd writes an inbox report from a read-only database connection.
func reportCmd(ctx context.Context, args []string, stdout io.Writer, now time.Time) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(fs.Output(), reportUsage) }
	db := fs.String("db", defaultDB(), "SQLite database path")
	to := fs.String("to", "", "recipient agent")
	var start *time.Time
	end := &now
	fs.Func("since", "start date or RFC3339 time, inclusive", reportTime("since", &start))
	fs.Func("until", "end date or RFC3339 time, exclusive", reportTime("until", &end))
	asJSON := fs.Bool("json", false, "write JSON")
	out := fs.String("out", "", "write to a file")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("usage: %s", reportUsage)
	}
	since := end.Add(-7 * 24 * time.Hour)
	if start != nil {
		since = *start
	}
	if !since.Before(*end) {
		return fmt.Errorf("usage: --since must be before --until")
	}
	if *out != "" {
		absDB, err := filepath.Abs(*db)
		if err != nil {
			return err
		}
		dbDir, err := reportDirectory(absDB, false)
		if err != nil {
			return fmt.Errorf("resolve database directory: %w", err)
		}
		outDir, err := reportDirectory(*out, true)
		if err != nil {
			return fmt.Errorf("resolve --out directory: %w", err)
		}
		if os.SameFile(dbDir, outDir) {
			return fmt.Errorf("--out must be outside the database directory")
		}
	}
	report, err := store.ReadInboxReport(ctx, *db, *to, since, *end, now)
	if err != nil {
		return fmt.Errorf("read inbox report: %w", err)
	}
	render := reportMarkdown.Execute
	if *asJSON {
		render = func(w io.Writer, data any) error { return json.NewEncoder(w).Encode(data) }
	}
	if *out == "" {
		return render(stdout, report)
	}
	var buf bytes.Buffer
	if err := render(&buf, report); err != nil {
		return err
	}
	return os.WriteFile(*out, buf.Bytes(), 0o644)
}

func reportDirectory(path string, allowMissing bool) (os.FileInfo, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return os.Stat(filepath.Dir(resolved))
	}
	if !allowMissing || !os.IsNotExist(err) {
		return nil, err
	}
	// A dangling symlink has a target directory we could not resolve.
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		return nil, err
	}
	parent, _ := filepath.Split(path)
	resolved, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, err
	}
	return os.Stat(resolved)
}

func reportTime(name string, bound **time.Time) func(string) error {
	return func(value string) error {
		for _, layout := range []string{time.RFC3339, time.DateOnly} {
			if t, err := time.Parse(layout, value); err == nil {
				*bound = &t
				return nil
			}
		}
		return fmt.Errorf("usage: --%s must be RFC3339 or YYYY-MM-DD", name)
	}
}

var reportMarkdown = template.Must(template.New("report").Funcs(template.FuncMap{
	"pct":     func(f *store.ReportFraction) string { return fmt.Sprintf("%.0f%%", 100*float64(*f)) },
	"label":   func(s string) string { return printable(s, false) },
	"minutes": func(f *float64) string { return fmt.Sprintf("%.2f", *f) },
}).Parse(`# Inbox report
Window {{.Since.Format "2006-01-02T15:04:05.999999999Z07:00"}} to {{.Until.Format "2006-01-02T15:04:05.999999999Z07:00"}} (end exclusive).
{{range .Recipients}}
## {{label .Recipient}}

- Total counted: {{.Total}}
- Excluded self-addressed: {{.ExcludedSelf}}{{if .BetweenSessions}} ({{.BetweenSessions}} between two of its sessions; see Between sessions){{end}}
- Excluded system senders: {{.ExcludedSystem}}
- Priority:{{range .Sections.priority}} {{.Name}} {{.Count}} ({{pct .Share}}){{end}}
- Kind:{{range .Sections.kind}} {{label .Name}} {{.Count}}{{else}} none counted{{end}}
- Would route:
  - By route:{{range .Sections.route}} {{label .Name}}: {{.Count}}.{{else}} none recorded.{{end}}
  - By kind source:{{range .Sections.kind_source}} {{label .Name}}: {{.Count}}.{{else}} none recorded.{{end}}
  - By kind warning:{{range .Sections.kind_warning}} {{label .Name}}: {{.Count}}.{{else}} none recorded.{{end}}
- Senders (a delivery is a 30-second bucket; it counts for every sender with mail in it, and "alone" for one no other sender's mail reached the recipient in, its own sessions included):{{range .Sections.senders}}
  - {{label .Name}}: {{.Count}}{{with .Priorities}} ({{range $i, $p := .}}{{if $i}}, {{end}}{{$p.Name}} {{$p.Count}}{{end}}){{end}}{{if .Deliveries}}, in {{.Deliveries}} deliveries ({{.Alone}} alone){{end}}{{range .Sessions}}
    - {{label .Name}}: {{.Count}}{{end}}{{else}} none counted{{end}}
{{- if .BetweenSessions}}
- Between sessions (mail from one of its sessions to another; a delivery is a 30-second bucket at the session that took the mail, and "alone" means no other party's mail reached that session in it):
  - From:{{range .Sections.between_sessions}}
    - {{label .Name}}: {{.Count}}{{with .Priorities}} ({{range $i, $p := .}}{{if $i}}, {{end}}{{$p.Name}} {{$p.Count}}{{end}}){{end}}{{if .Deliveries}}, in {{.Deliveries}} deliveries ({{.Alone}} alone){{end}}{{end}}
  - To:{{range .Sections.between_sessions_to}} {{label .Name}} {{.Count}}.{{end}}
{{- end}}
- Shape:{{range .Sections.shape}} {{.Name}}: {{.Count}} ({{.Replied}} replied).{{end}}
- Answered: {{.Answered.Count}} ({{pct .Answered.Share}}). Not answered: {{.NotAnswered}}.
- Deliveries: {{.DeliveryWakes}} distinct 30-second buckets.
- Back-to-back: {{.BackToBack}}.
- Size:{{range .Sections.size}} {{label .Name}}: {{.Count}}.{{end}}
- Holding:{{range .Sections.priority}}
  - {{.Name}}: {{.Holding.Released}} released, {{.Holding.Held}} held, {{if .Holding.Delivered}}{{.Holding.Delivered}} delivered, {{minutes .Holding.AvgMinutes}} average and {{minutes .Holding.MaxMinutes}} maximum minutes to delivery{{else}}none delivered{{end}}.{{end}}
- No action by sender:{{range .Sections.no_action_by_sender}} {{label .Name}}: {{.Count}} of {{.Eligible}} eligible{{if .Share}} ({{pct .Share}}){{end}}, {{.Pending}} within 24 h.{{else}} none counted{{end}}
- No action by kind:{{range .Sections.no_action_by_kind}} {{label .Name}}: {{.Count}} of {{.Eligible}} eligible{{if .Share}} ({{pct .Share}}){{end}}, {{.Pending}} within 24 h.{{else}} none counted{{end}}
{{else}}No recipients had mail in this window.
{{end}}`))
