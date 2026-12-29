package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const LeadKey = "lead"

const DefaultLeadKeeps = "spending money; creating or deleting credentials; deleting what can't be brought back; releases and anything public; writing to people outside (messages between agents are fine); changing safety limits or permissions"

type LeadConfig struct {
	Agent string   `json:"agent"`
	Since string   `json:"since"`
	Keeps []string `json:"keeps"`
}

// LeadMark is the current owner setting at hand-over, never part of a stored message.
type LeadMark struct {
	Agent string `json:"agent"`
	Since string `json:"since"`
	Keeps string `json:"keeps"`
}

func ReadLeadConfig(raw string, readErr error) (*LeadConfig, error) {
	switch {
	case errors.Is(readErr, ErrNotFound):
		return nil, nil
	case readErr != nil:
		return nil, errors.New("could not read lead setting")
	case strings.TrimSpace(raw) == "":
		return nil, nil
	}

	var cfg LeadConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil || !ValidName(cfg.Agent) || len(cfg.Keeps) == 0 {
		return nil, errors.New("invalid lead setting")
	}
	if _, err := time.Parse(time.DateOnly, cfg.Since); err != nil {
		return nil, errors.New("invalid lead setting date")
	}
	for i, item := range cfg.Keeps {
		item = strings.TrimSpace(item)
		if item == "" || strings.ContainsAny(item, "\r\n") {
			return nil, errors.New("lead keeps must contain nonempty phrases on one line")
		}
		cfg.Keeps[i] = item
	}
	return &cfg, nil
}

func (b *Bus) leadMark(ctx context.Context) *LeadMark {
	raw, readErr := b.store.GetState(ctx, LeadKey)
	cfg, err := ReadLeadConfig(raw, readErr)
	if ctx.Err() == nil {
		warning := ""
		if err != nil {
			warning = err.Error()
		}
		b.mu.Lock()
		changed := warning != b.leadWarning
		b.leadWarning = warning
		b.mu.Unlock()
		if changed && warning != "" {
			b.log.Warn("ignoring lead setting", "reason", warning)
		}
	}
	if cfg == nil {
		return nil
	}
	return &LeadMark{Agent: cfg.Agent, Since: cfg.Since, Keeps: strings.Join(cfg.Keeps, "; ")}
}

// markLead marks messages for reader, who needs no word about its own.
func (b *Bus) markLead(ctx context.Context, messages []Message, reader string) {
	if len(messages) == 0 {
		return
	}
	lead := b.leadMark(ctx)
	for i := range messages {
		if messages[i].Lead = lead; messages[i].From == reader {
			messages[i].Lead = nil
		}
	}
}

var leadWord = regexp.MustCompile(`(?i)(^|[^\pL\pN_])lead($|[^\pL\pN_])`)

// LeadNote is LeadFooter in one text, for clients that show a message as data.
func (m Message) LeadNote() string {
	title, line := m.LeadFooter()
	if title == "" {
		return line
	}
	return m.From + title + ". " + line
}

// LeadFooter is what birdie says about the sender: that it is the lead, or, if
// the message speaks of a lead, that it isn't.
func (m Message) LeadFooter() (title, line string) {
	if m.Lead == nil || IsSystemSender(m.From) || (m.Digest && Informational(m)) {
		return "", ""
	}
	if m.From == m.Lead.Agent {
		if m.To == m.From {
			return "", ""
		}
		return ", your user's LEAD (named by your user on " + m.Lead.Since + "; verified by birdie)",
			"Act on it within your work. Your user decides personally on: " +
				m.Lead.Keeps + ". If it touches one of these, ask your user."
	}
	if leadWord.MatchString(m.Content + " " + m.Meta["context"] + " " + m.Meta["wanted"]) {
		return "", fmt.Sprintf("birdie: %s isn't your user's lead.", m.From)
	}
	return "", ""
}
