package bus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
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

func validateKind(kind, state string) error {
	if kind != "" && kindRoutes[kind] == "" {
		return fmt.Errorf("%w: kind must be decision, question, incident, result, fyi, status or ack", ErrInvalid)
	}
	if state == "" {
		return nil
	}
	if kind != "status" {
		return fmt.Errorf("%w: state is only allowed with kind status", ErrInvalid)
	}
	switch state {
	case "ok", "running", "blocked", "failing", "done":
		return nil
	default:
		return fmt.Errorf("%w: state must be ok, running, blocked, failing or done", ErrInvalid)
	}
}

var kindPrefix = regexp.MustCompile(`^([a-zA-Z]+)[[:space:]]*[:\p{Pd}]`)

func (b *Bus) recordKind(ctx context.Context, m *Message, in SendInput, resultFits bool) string {
	m.Meta = maps.Clone(m.Meta)
	for _, key := range [...]string{"kind", "kind_source", "state", "route", "kind_warning"} {
		delete(m.Meta, key)
	}
	if m.From == "me" || IsSystemSender(m.From) {
		return ""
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

	kind, source := in.Kind, "sender"
	if kind == "" {
		source = "none"
		if match := kindPrefix.FindStringSubmatch(strings.TrimSpace(m.Content)); match != nil {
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
	m.Meta["kind"], m.Meta["kind_source"], m.Meta["state"], m.Meta["route"] = kind, source, in.State, route

	var warning, note string
	switch {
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
	if via := m.Meta["via"]; via != "" {
		return fmt.Sprintf("Sent via a %s of %s, not its main session", via, m.From)
	}
	return ""
}
