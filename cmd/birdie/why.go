package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"birdie/internal/store"
)

type adrMatch struct {
	Path  string `json:"path"`
	Title string `json:"title"`
}

type whyResults struct {
	Decisions []store.DecisionMatch `json:"decisions"`
	ADRs      []adrMatch            `json:"adrs"`
}

func whyCmd(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("why", flag.ContinueOnError)
	limit := fs.Int("limit", 5, "maximum decision results")
	asJSON := fs.Bool("json", false, "show results as JSON")
	db := fs.String("db", defaultDB(), "SQLite database path")
	var roots []string
	fs.Func("adr-root", "repository glob to search for ADRs (repeatable)", func(value string) error {
		roots = append(roots, value)
		return nil
	})
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" || *limit < 1 {
		return fmt.Errorf(`usage: birdie why "<query>" [--limit N] [--json] [--db PATH] [--adr-root GLOB], with N a positive integer`)
	}
	if len(roots) == 0 {
		roots = []string{"~/repos/*"}
	}
	terms := strings.FieldsFunc(strings.ToLower(pos[0]), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	})
	var result whyResults
	result.Decisions, err = store.SearchDecisions(ctx, *db, terms, *limit)
	if err != nil {
		return fmt.Errorf("search decision log: %w", err)
	}
	result.ADRs, err = searchADRs(ctx, roots, terms)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(out).Encode(result)
	}
	var report strings.Builder
	for _, d := range result.Decisions {
		fmt.Fprintf(&report, "%s  %s  %s  %s -> %s  %s  %s\n",
			d.Date, d.Verdict, d.Target, d.Sender, d.Recipient, d.MessageID, d.Ask)
	}
	for _, adr := range result.ADRs {
		fmt.Fprintf(&report, "%s  %s\n", adr.Path, adr.Title)
	}
	if report.Len() == 0 {
		report.WriteString("No matching decisions or ADRs.\n")
	}
	_, err = io.WriteString(out, report.String())
	return err
}

func searchADRs(ctx context.Context, roots, terms []string) ([]adrMatch, error) {
	matches := []adrMatch{}
	if len(terms) == 0 {
		return matches, nil
	}
	type rankedADR struct {
		adrMatch
		score int
	}
	var ranked []rankedADR
	seen := map[string]bool{}
	for _, root := range roots {
		if rest, ok := strings.CutPrefix(root, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			root = filepath.Join(home, rest)
		}
		files, err := filepath.Glob(filepath.Join(root, "docs", "adr", "*.md"))
		if err != nil {
			return nil, fmt.Errorf("invalid ADR root %q: %w", root, err)
		}
		for _, path := range files {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			info, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			content := strings.ToLower(string(data))
			score := 0
			for _, term := range terms {
				score += strings.Count(content, term)
			}
			if score > 0 {
				ranked = append(ranked, rankedADR{adrMatch{path, adrTitle(string(data), info.Name())}, score})
			}
		}
	}
	slices.SortFunc(ranked, func(a, b rankedADR) int {
		if order := cmp.Compare(b.score, a.score); order != 0 {
			return order
		}
		return cmp.Compare(a.Path, b.Path)
	})
	for _, match := range ranked[:min(3, len(ranked))] {
		matches = append(matches, match.adrMatch)
	}
	return matches, nil
}

func adrTitle(content, fallback string) string {
	var first string
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if first == "" {
			first = line
		}
		if title, ok := strings.CutPrefix(line, "# "); ok && title != "" {
			return title
		}
	}
	if first != "" {
		return first
	}
	return fallback
}
