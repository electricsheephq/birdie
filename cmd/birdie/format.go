package main

import (
	"os"
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/show"
)

var (
	sessionName = show.SessionName
	span        = show.Span
	ago         = show.Ago
	printable   = show.Printable
	clip        = show.Clip
)

// sessionAddress is how other agents reach a session.
func sessionAddress(s bus.Session) string {
	if s.Address != "" {
		return s.Address
	}
	if s.Name != "" {
		return s.Agent + "/" + s.Name
	}
	return s.Agent + "/" + s.ID
}

// sessionLabel is how people read a session: "Claude Code · birdie".
func sessionLabel(a bus.Agent, s bus.Session) string {
	return printable(a.DisplayName(), false) + " · " + sessionName(s)
}

// sessionState says what a session is doing: busy, idle 12m or waiting 3m
// when its agent says, live when it doesn't, and offline 20m once it stopped.
func sessionState(s bus.Session, now time.Time) string {
	if !s.Live(now) {
		return "offline " + span(now.Sub(s.StoppedAt()))
	}
	switch s.State {
	case bus.StateBusy:
		return "busy"
	case bus.StateIdle, bus.StateWaiting:
		return s.State + " " + span(now.Sub(s.ActiveAt))
	}
	return "live"
}

// homePath shortens a path in the home folder to start with ~.
func homePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || p == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, home+string(os.PathSeparator)); ok {
		return "~" + string(os.PathSeparator) + rest
	}
	return p
}

// errorText makes a delivery error fit in a sentence.
func errorText(s string, n int) string {
	return clip(strings.TrimRight(printable(strings.TrimSpace(s), false), "."), n)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
