package bus

import (
	"fmt"
	"slices"
	"strings"
)

func blandStatus(state string) bool {
	return state == "ok" || state == "running" || state == "done"
}

// TriageClaim groups an already selected claim in sequence order. It annotates
// the visible leads and returns the final lead ID of every hidden row.
// The client may have shown reclaimed rows already, so they get no folds or trails.
func TriageClaim(msgs []Message, reclaimed map[string]bool) ([]Message, map[string]string) {
	folded := make(map[string]string)
	ready := make(map[string]int)
	freshReady := make(map[string]int)
	status := make(map[[2]string][]int)
	for i, m := range msgs {
		if m.Priority != "p3" {
			ready[m.ThreadID] = i
			if !reclaimed[m.ID] {
				freshReady[m.ThreadID] = i
			}
		}
		if m.Meta["kind"] == "status" {
			key := [2]string{m.From, m.ThreadID}
			status[key] = append(status[key], i)
		}
	}
	for _, group := range status {
		leads := make(map[string]int)
		var states []string
		distinct, hasFold := false, false
		for _, i := range slices.Backward(group) {
			m := msgs[i]
			state := m.Meta["state"]
			if blandStatus(state) || state == "blocked" || state == "failing" {
				distinct = distinct || (len(states) > 0 && state != states[0])
				states = append(states, state)
			}
			// Keep questions and deadlines visible to the recipient.
			if m.Priority == "p3" && blandStatus(state) && !AsksQuestions(m) && m.Meta["proceed_at"] == "" {
				if lead, found := leads[state]; found {
					folded[m.ID] = msgs[lead].ID
					msgs[lead].Folded++
					hasFold = true
				} else if !reclaimed[m.ID] {
					leads[state] = i
				}
			}
		}
		last := &msgs[group[len(group)-1]]
		if !reclaimed[last.ID] && (distinct || hasFold) {
			last.Trail = formatTrail(states)
		}
	}

	kept := make(map[string]int)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := &msgs[i]
		lead, canCap := freshReady[m.ThreadID]
		if !canCap || m.Priority != "p3" || folded[m.ID] != "" {
			continue
		}
		kind := m.Meta["kind"]
		if !AsksQuestions(*m) && m.Meta["proceed_at"] == "" && (kind == "fyi" || (kind == "status" && blandStatus(m.Meta["state"]))) {
			kept[m.ThreadID]++
			if kept[m.ThreadID] > 10 {
				folded[m.ID] = msgs[lead].ID
				msgs[lead].More += 1 + m.Folded
			}
		}
	}
	for id, lead := range folded {
		// A capped status lead's earlier rows follow it to the ready row.
		if target := folded[lead]; target != "" {
			folded[id] = target
		}
	}

	var urgent, otherReady []int
	var critical, digest []Message
	rides := make(map[int][]Message)
	for i, m := range msgs {
		lead, ridesWithReady := ready[m.ThreadID]
		m.Digest = m.Priority == "p3"
		switch {
		case folded[m.ID] != "":
		case m.Digest && ridesWithReady:
			rides[lead] = append(rides[lead], m)
		case m.Digest && m.Meta["kind"] == "status" && (m.Meta["state"] == "blocked" || m.Meta["state"] == "failing"):
			critical = append(critical, m)
		case m.Digest:
			digest = append(digest, m)
		case m.Priority == "p0":
			urgent = append(urgent, i)
		default:
			otherReady = append(otherReady, i)
		}
	}
	out := make([]Message, 0, len(msgs)-len(folded))
	for _, i := range append(urgent, otherReady...) {
		out = append(out, msgs[i])
		out = append(out, rides[i]...)
	}
	out = append(out, critical...)
	return append(out, digest...), folded
}

func formatTrail(states []string) string {
	slices.Reverse(states)
	var runs []string
	for i := 0; i < len(states); {
		j := i + 1
		for j < len(states) && states[j] == states[i] {
			j++
		}
		if j-i == 1 {
			runs = append(runs, states[i])
		} else {
			runs = append(runs, fmt.Sprintf("%s x%d", states[i], j-i))
		}
		i = j
	}
	return strings.Join(runs, " -> ")
}
