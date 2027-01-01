package main

import (
	"context"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestSessionReplyLiftSetsAndReadsTheEffectiveSetting(t *testing.T) {
	st, run := mailSettingSessions(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"claude"}, "claude: reply lift is on: a first reply sent as p3 is raised to p1, unless it answers"},
		{[]string{"claude", "all"}, "claude: reply lift is all: every first reply sent as p3 is raised to p1"},
		{[]string{"claude", "off"}, "claude: reply lift is off: a reply sent as p3 stays p3"},
		{[]string{"claude/lcm-x"}, "claude/lcm-x: reply lift is off"},
		{[]string{"claude/a1b2", "on"}, "claude/lcm-x: reply lift is on"},
		{[]string{"claude/lcm-x#a1b2"}, "claude/lcm-x: reply lift is on"},
		{[]string{"claude/next", "off"}, "no session has this name yet"},
		{[]string{"claude"}, "claude: reply lift is off"},
	} {
		out, err := run(append([]string{"reply-lift"}, tc.args...)...)
		if err != nil || !strings.Contains(out, tc.want) {
			t.Errorf("%v: output = %q, err = %v; want %q", tc.args, out, err, tc.want)
		}
		if tc.args[0] == "claude/lcm-x#a1b2" && !strings.Contains(out, "covers: claude/lcm-x#a1b2 (running), claude/lcm-x#c3d4 (stopped)") {
			t.Errorf("coverage = %q", out)
		}
	}
	a, err := st.GetAgent(context.Background(), "claude")
	if err != nil || len(a.Config) != 3 || a.Config["reply_lift"] != "off" ||
		a.Config["reply_lift:lcm-x"] != "on" || a.Config["reply_lift:next"] != "off" {
		t.Errorf("config = %v, err = %v", a.Config, err)
	}
}

func TestSessionReplyLiftRejectsBadTargetsAndValues(t *testing.T) {
	st, run := mailSettingSessions(t)
	ctx := context.Background()
	if err := bus.New(st, nil).ReportSession(ctx, "claude", "unnamed", bus.SessionInput{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"reply-lift", "claude", "p3"}, "usage: birdie session reply-lift"},
		{[]string{"reply-lift", "claude/lcm-x@"}, "usage: birdie session reply-lift"},
		{[]string{"reply-lift", "claude/lcm-x#missing", "off"}, "no recent session matches"},
		{[]string{"reply-lift", "claude/unnamed", "off"}, "has no name; set reply lift for claude instead"},
		{nil, "reply-lift AGENT[/NAME] [on|all|off|inherit]"},
		{[]string{"reply-lift", "claude", "inherit"}, "usage: birdie session reply-lift"},
	} {
		out, err := run(tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Errorf("%v: output = %q, err = %v; want error containing %q", tc.args, out, err, tc.want)
		}
	}
	a, err := st.GetAgent(ctx, "claude")
	if err != nil || len(a.Config) != 0 {
		t.Errorf("config = %v, err = %v", a.Config, err)
	}
	if !strings.Contains(usage, "birdie session reply-lift AGENT[/NAME] [on|all|off|inherit]") {
		t.Error("birdie help omits the session reply-lift command")
	}
}

func TestSessionReplyLiftInheritClearsTheSessionValue(t *testing.T) {
	st, run := mailSettingSessions(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"claude/lcm-x", "off"}, "claude/lcm-x: reply lift is off"},
		{[]string{"claude", "off"}, "claude: reply lift is off"},
		{[]string{"claude/lcm-x", "on"}, "claude/lcm-x: reply lift is on"},
		{[]string{"claude/a1b2", "inherit"}, "claude/lcm-x: reply lift is off"},
		{[]string{"claude/lcm-x"}, "claude/lcm-x: reply lift is off"},
	} {
		out, err := run(append([]string{"reply-lift"}, tc.args...)...)
		if err != nil || !strings.Contains(out, tc.want) {
			t.Errorf("%v: output = %q, err = %v; want %q", tc.args, out, err, tc.want)
		}
	}
	a, err := st.GetAgent(context.Background(), "claude")
	if _, ok := a.Config["reply_lift:lcm-x"]; err != nil || ok || a.Config["reply_lift"] != "off" {
		t.Errorf("config = %v, err = %v; want only reply_lift=off", a.Config, err)
	}
}
