// Package show writes what birdie shows as text: the board, the same for the
// command, the tools and the daemon.
package show

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"birdie/internal/bus"
)

// SessionName is a session's name, or its id when it has none.
func SessionName(s bus.Session) string {
	if s.Name != "" {
		return Printable(s.Name, false)
	}
	return Printable(s.ID, false)
}

// Span says roughly how long d is: 40s, 12m, 3h, 2d.
func Span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(int(d/time.Second), 0))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}

// Ago says how long before now t was.
func Ago(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return Span(now.Sub(t)) + " ago"
}

// Printable replaces control characters in text from other agents, so it
// can't move the cursor or recolor the terminal. With lines set, newlines
// stay; otherwise they and tabs become spaces, to keep tables in line.
func Printable(s string, lines bool) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' && lines:
			return r
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return '�'
		}
		return r
	}, s)
}

// Clip shortens s to at most n characters, marking the cut.
func Clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
