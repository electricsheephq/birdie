package bus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const KindsModeKey = "kinds_mode"

var kindRoutes = map[string]string{
	"decision": "turn",
	"question": "turn",
	"incident": "turn",
	"result":   "turn",
	"fyi":      "digest",
	"status":   "digest",
	"ack":      "stored",
}

// Keep the delimiter on the same line as the kind, so a list on the next line does not count.
var kindPrefix = regexp.MustCompile(`^(?:(?:#+|-)[\t\p{Zs}]+|\*\*|__)*([a-zA-Z]+)(?:\*\*|__)?[\t\p{Zs}]*(?:[:：]|\p{Pd}[[:space:]\p{Zs}])`)

func (b *Bus) recordKind(ctx context.Context, m *Message, in SendInput, resultFits bool) string {
	m.Meta = maps.Clone(m.Meta)
	ClearDecisionFormMeta(m.Meta)
	for _, key := range [...]string{"kind", "kind_source", "state", "route", "kind_warning", "proceed_at"} {
		delete(m.Meta, key)
	}
	if via := m.Meta["via"]; via != "delegate" && via != "background" {
		delete(m.Meta, "via")
	}
	if m.From == "me" || IsSystemSender(m.From) {
		return ""
	}

	kind, state := strings.ToLower(in.Kind), in.State
	if kindRoutes[kind] == "" {
		kind = ""
	}
	switch state {
	case "ok", "running", "blocked", "failing", "done":
		if kind != "status" {
			state = ""
		}
	default:
		state = ""
	}
	invalid := (in.Kind != "" && kind == "") || (in.State != "" && state == "")
	if kind != "" {
		if m.Meta == nil {
			m.Meta = make(map[string]string)
		}
		m.Meta["kind"] = kind
		if state != "" {
			m.Meta["state"] = state
		}
	}

	mode, err := b.store.GetState(ctx, KindsModeKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		// Shadow records must never stand between a sender and delivery.
		b.log.Warn("could not read kinds mode", "err", err)
		return ""
	}
	if mode == "off" {
		return ""
	}

	source := "sender"
	if kind == "" {
		source = "none"
	}
	if in.Kind == "" {
		if match := kindPrefix.FindStringSubmatch(strings.TrimLeftFunc(m.Content, unicode.IsSpace)); match != nil {
			if candidate := strings.ToLower(match[1]); kindRoutes[candidate] != "" {
				kind, source = candidate, "prefix"
			}
		}
	}
	route := kindRoutes[kind]
	if m.Priority == "p0" {
		route = "now"
	} else if route == "" {
		route = "digest"
	}
	if m.Meta == nil {
		m.Meta = make(map[string]string)
	}
	if source == "prefix" {
		m.Meta["kind"] = kind
	}
	m.Meta["kind_source"], m.Meta["route"] = source, route

	var warning, note string
	switch {
	case invalid:
		warning, note = "invalid", "choose a listed kind and use a listed state only with status."
	case kind == "result" && !resultFits:
		warning, note = "result_not_answer", "a result should answer the recipient or follow a thread they are part of."
	case kind == "ack" && AsksQuestions(*m):
		warning, note = "ack_asks", "use question if you need an answer."
	case kind == "" && in.KindAware:
		warning, note = "missing", "once kinds are enforced this goes to the recipient's digest."
		if route == "now" {
			note = "p0 would still go out right away."
		}
	}
	if warning == "" {
		return ""
	}
	m.Meta["kind_warning"] = warning
	if in.KindAware {
		return "kind: " + warning + "; " + note
	}
	return ""
}

// Informational reports whether m is an fyi or status message. Questions and deadlines keep their
// own instructions, whatever kind the sender gave them.
func Informational(m Message) bool {
	kind := m.Meta["kind"]
	return !IsSystemSender(m.From) && !AsksQuestions(m) && m.Meta["proceed_at"] == "" && (kind == "fyi" || kind == "status")
}

// NeedsNoReply reports whether m is informational and nothing in it suggests that it may need an
// answer: it names no wanted result, isn't urgent, and reports no problem.
func NeedsNoReply(m Message) bool {
	state := m.Meta["state"]
	return Informational(m) && m.Meta["wanted"] == "" && m.Priority != "p0" && state != "blocked" && state != "failing"
}

// askedInProse finds a question mark that ends a word, with any punctuation after it, so none within
// a link. One in fourteen letters sent as an fyi, a status or a result holds one.
var askedInProse = regexp.MustCompile(`\?[\pP\pS]*([\s\pZ]|$)`)

// askedNothing reports whether m's sender chose a kind that asks nothing, and nothing in m suggests
// that it may need an answer. A result is judged as an fyi is.
func askedNothing(m Message) bool {
	if m.Meta["kind"] == "result" {
		m.Meta = maps.Clone(m.Meta)
		m.Meta["kind"] = "fyi"
	}
	return NeedsNoReply(m) && m.Meta["kind_source"] != "prefix" && !startsDecision(m.Content) && !askedInProse.MatchString(m.Content)
}

// WantsAnswer reports whether m asks its recipient something: a question, a decision, or a deadline
// to object by. A decision that one of owners sends is an answer.
func WantsAnswer(m Message, owners []string) bool {
	if IsSystemSender(m.From) {
		return false
	}
	return AsksQuestions(m) || m.Meta["kind"] == "question" || m.Meta["proceed_at"] != "" ||
		(m.Meta["kind"] == "decision" && !slices.Contains(owners, m.From))
}

// KindLabel is the message kind and its state, when present.
func (m Message) KindLabel() string {
	kind := m.Meta["kind"]
	if state := m.Meta["state"]; kind != "" && state != "" {
		return kind + " (" + state + ")"
	}
	return kind
}

// SentVia describes provenance supplied by the sender.
func (m Message) SentVia() string {
	// Checked again here: rows stored by an older daemon were never filtered.
	if via := m.Meta["via"]; via == "delegate" || via == "background" {
		return fmt.Sprintf("Sent via a %s of %s, not its main session", via, m.From)
	}
	return ""
}

func (m Message) ProceedAt() time.Time {
	at, _ := time.Parse(time.RFC3339, m.Meta["proceed_at"])
	return at
}

func (m Message) ProceedLine() string {
	at := m.ProceedAt()
	if at.IsZero() {
		return ""
	}
	local := at.Local()
	layout := "15:04"
	if local.Format(time.DateOnly) != m.CreatedAt.Local().Format(time.DateOnly) {
		layout = "Jan 2 15:04"
	}
	return fmt.Sprintf("The sender proceeds at %s unless you object. To object, reply before then, starting HOLD. To let the sender go ahead sooner, call ack_message without a note.", local.Format(layout))
}
