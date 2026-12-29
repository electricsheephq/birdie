package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const DecisionFormKey = "decision_form"

type DecisionFormConfig struct {
	Mode               string   `json:"mode"`
	Owners             []string `json:"owners"`
	Required           []string `json:"required"`
	BlockChars         int      `json:"block_chars"`
	NotUrgentPhrases   []string `json:"not_urgent_phrases"`
	OneWayNeedsHolding bool     `json:"one_way_needs_holding"`
	OneWayNeedsPlan    bool     `json:"one_way_needs_plan"`
	LintBlockChars     bool     `json:"lint_block_chars"`
	LintOneWaySections bool     `json:"lint_one_way_sections"`
	LintTargetPin      bool     `json:"lint_target_pin"`
	LintBundled        bool     `json:"lint_bundled"`
	LintNotUrgent      bool     `json:"lint_not_urgent"`
	LintWrongKind      bool     `json:"lint_wrong_kind"`
}

func DefaultDecisionFormConfig() DecisionFormConfig {
	return DecisionFormConfig{
		Mode: "warn", Owners: []string{"eva"},
		Required:   []string{"DECISION", "RECOMMEND", "TARGET", "DOOR", "UNDO", "WAIT", "CONFIDENCE"},
		BlockChars: 1500, NotUrgentPhrases: []string{"no hurry", "not urgent", "whenever", "for your digest"},
		OneWayNeedsHolding: true, OneWayNeedsPlan: true,
		LintBlockChars: true, LintOneWaySections: true, LintTargetPin: true,
		LintBundled: true, LintNotUrgent: true, LintWrongKind: true,
	}
}

func ReadDecisionFormConfig(raw string, readErr error, log *slog.Logger) DecisionFormConfig {
	if errors.Is(readErr, ErrNotFound) {
		return DefaultDecisionFormConfig()
	}
	if readErr != nil {
		log.Warn("could not read decision form config", "err", readErr)
	} else if cfg, err := parseDecisionFormConfig(raw); err == nil {
		return cfg
	} else {
		log.Warn("invalid decision form config; using defaults")
	}
	return DefaultDecisionFormConfig()
}

var (
	formField       = regexp.MustCompile(`^[A-Z][A-Z0-9_-]*( [A-Z][A-Z0-9_-]*)*$`)
	targetPin       = regexp.MustCompile(`(?i)\b[0-9a-f]{7,40}\b|\bv?[0-9]+\.[0-9]+(?:\.[0-9]+)*\b|#[0-9]+\b|\bt_[a-z0-9_-]+`)
	replyCue        = regexp.MustCompile(`(?i)\breply:\s*\S`)
	doorType        = regexp.MustCompile(`(?i)^(one-way|two-way)\b`)
	confidenceLevel = regexp.MustCompile(`(?i)^(high|medium|low)\b`)
	planLink        = regexp.MustCompile(`(?:^|[^\pL\pN_./~-])(?:~?/|(?i:https?://|file:///))\.?[\pL\pN_]`)
	noPlan          = regexp.MustCompile(`(?i)^\W*(?:none|no plan)\b\W*because\b[^<\pL\pN]*[\pL\pN]`) // not the template's <why>
	undoOnDoor      = regexp.MustCompile(`(?i)\bUNDO\s*:\s*(\S.*)`)
)

func parseDecisionFormConfig(raw string) (DecisionFormConfig, error) {
	cfg := DefaultDecisionFormConfig()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return cfg, errors.New("decision form config must be a JSON object")
	}
	for key, value := range fields {
		if string(value) == "null" {
			return cfg, fmt.Errorf("%s cannot be null", key)
		}
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, err
	}
	switch cfg.Mode {
	case "off", "warn", "enforce":
	default:
		return cfg, errors.New("mode must be off, warn or enforce")
	}
	if cfg.BlockChars < 1 {
		return cfg, errors.New("block_chars must be positive")
	}
	for i, owner := range cfg.Owners {
		owner = strings.TrimSpace(owner)
		if !ValidName(owner) {
			return cfg, errors.New("owners must be agent names")
		}
		cfg.Owners[i] = owner
	}
	for i, field := range cfg.Required {
		field = strings.ToUpper(strings.TrimSpace(field))
		if !formField.MatchString(field) {
			return cfg, errors.New("required must contain field names")
		}
		// These end the block or sit inside another line, so a check for them could never pass.
		if slices.Contains(memoSections, field) || strings.HasPrefix(field, "COST") || field == "GAPS" {
			return cfg, fmt.Errorf("required can't include %s: the decision block never holds it as its own line", field)
		}
		cfg.Required[i] = field
	}
	for i, phrase := range cfg.NotUrgentPhrases {
		phrase = strings.ToLower(strings.TrimSpace(phrase))
		if phrase == "" {
			return cfg, errors.New("not_urgent_phrases must contain nonempty phrases")
		}
		cfg.NotUrgentPhrases[i] = phrase
	}
	return cfg, nil
}

func (cfg DecisionFormConfig) WithSetting(key, value string) (DecisionFormConfig, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return cfg, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return cfg, err
	}
	if _, ok := fields[key]; !ok {
		return cfg, fmt.Errorf("unknown decision form setting %q", key)
	}
	switch key {
	case "mode":
		fields[key], _ = json.Marshal(value)
	case "owners", "required", "not_urgent_phrases":
		if strings.HasPrefix(strings.TrimSpace(value), "[") {
			fields[key] = json.RawMessage(value)
		} else {
			items := []string{}
			if value != "" {
				items = strings.Split(value, ",")
			}
			fields[key], _ = json.Marshal(items)
		}
	default:
		if key != "block_chars" {
			switch value {
			case "on":
				value = "true"
			case "off":
				value = "false"
			}
		}
		fields[key] = json.RawMessage(value)
	}
	raw, err = json.Marshal(fields)
	if err != nil {
		return cfg, err
	}
	return parseDecisionFormConfig(string(raw))
}

func IsDecisionFormMeta(key string) bool {
	return key == "form" || key == "form_lint" || key == "form_missing"
}

func ClearDecisionFormMeta(meta map[string]string) {
	delete(meta, "form")
	delete(meta, "form_lint")
	delete(meta, "form_missing")
}

type decisionBlock struct {
	fields           map[string]string
	sections         []string
	chars, decisions int
}

var memoSections = []string{"PROBLEM", "OPTIONS", "RISK", "SCOPE"}

func unbold(line string) string {
	return strings.TrimSpace(strings.ReplaceAll(line, "**", ""))
}

// Senders format the block as markdown: list and heading marks, __ and *, a full-width colon.
var (
	fieldMarks = strings.NewReplacer("**", "", "__", "", "：", ":")
	listMark   = regexp.MustCompile(`^(?:#+|[-*•+]|[0-9]+[.)])[\t ]+`)
)

func plainLine(line string) string {
	return listMark.ReplaceAllString(strings.TrimSpace(fieldMarks.Replace(line)), "")
}

func readDecisionBlock(content string) decisionBlock {
	block := decisionBlock{fields: make(map[string]string)}
	inBlock := true
	chars := strings.Builder{}
	for line := range strings.SplitSeq(content, "\n") {
		plain := plainLine(line)
		field, value, hasColon := strings.Cut(plain, ":")
		field, value = strings.ToUpper(strings.Trim(field, "*` ")), strings.TrimSpace(strings.TrimLeft(value, "*` "))
		if hasColon && field == "DECISION" {
			block.decisions++
		}
		if hasColon && slices.Contains(memoSections, field) {
			block.sections = append(block.sections, field)
		}
		// A memo section ends the block only once the block has begun: a "- Risk: low" line above it is not one.
		_, begun := block.fields["DECISION"]
		ends := (hasColon && (slices.Contains(memoSections, field) || strings.HasPrefix(field, "COST"))) || strings.HasPrefix(plain, "---")
		if begun && ends {
			inBlock = false
		}
		if inBlock {
			chars.WriteString(line)
			chars.WriteByte('\n')
			if hasColon {
				if _, exists := block.fields[field]; !exists {
					block.fields[field] = value
				}
			}
		}
	}
	block.chars = utf8.RuneCountInString(strings.TrimSpace(chars.String()))
	// Senders separate UNDO from the door with "·", ";", "|" and others, so any separator counts.
	if match := undoOnDoor.FindStringSubmatch(block.fields["DOOR"]); match != nil && block.fields["UNDO"] == "" {
		block.fields["UNDO"] = strings.TrimSpace(match[1])
	}
	return block
}

func (block decisionBlock) has(field string) bool {
	value := block.fields[field]
	switch field {
	case "DECISION":
		return replyCue.MatchString(value)
	case "DOOR":
		return doorType.MatchString(value)
	case "CONFIDENCE":
		return confidenceLevel.MatchString(value)
	case "PLAN":
		return planLink.MatchString(value) || noPlan.MatchString(value)
	default:
		return value != ""
	}
}

type formCheck struct {
	missing, lint []string
}

const noProceedAt = "one_way_proceed_at"
const needsHolding = "one_way_wait"

func (cfg DecisionFormConfig) check(m Message) formCheck {
	return cfg.checkBlock(m, readDecisionBlock(m.Content))
}

func (cfg DecisionFormConfig) checkBlock(m Message, block decisionBlock) formCheck {
	var check formCheck
	for _, field := range cfg.Required {
		if !block.has(field) && !slices.Contains(check.missing, field) {
			check.missing = append(check.missing, field)
		}
	}
	oneWay := strings.EqualFold(doorType.FindString(block.fields["DOOR"]), "one-way")
	if oneWay && cfg.OneWayNeedsHolding {
		if m.Meta["proceed_at"] != "" {
			check.missing = append(check.missing, noProceedAt)
		}
		if !strings.HasPrefix(strings.ToLower(block.fields["WAIT"]), "holding") {
			check.missing = append(check.missing, needsHolding)
		}
	}
	if oneWay && cfg.OneWayNeedsPlan && !block.has("PLAN") && !slices.Contains(check.missing, "PLAN") {
		check.missing = append(check.missing, "PLAN")
	}
	if cfg.LintBlockChars && block.chars > cfg.BlockChars {
		check.lint = append(check.lint, fmt.Sprintf("block_chars=%d", block.chars))
	}
	if oneWay && cfg.LintOneWaySections {
		for _, field := range memoSections {
			if !slices.Contains(block.sections, field) {
				check.lint = append(check.lint, "section="+field)
			}
		}
	}
	if target, present := block.fields["TARGET"]; cfg.LintTargetPin && present && !targetPin.MatchString(target) {
		check.lint = append(check.lint, "target_pin")
	}
	if cfg.LintBundled && block.decisions > 1 {
		check.lint = append(check.lint, "bundled")
	}
	if cfg.LintNotUrgent && m.Priority == "p1" {
		text := strings.ToLower(m.Content)
		for _, phrase := range cfg.NotUrgentPhrases {
			if strings.Contains(text, phrase) {
				check.lint = append(check.lint, "not_urgent")
				break
			}
		}
	}
	return check
}

func (b *Bus) recordDecisionForm(ctx context.Context, m *Message, kindAware bool) (string, error) {
	kind := m.Meta["kind"]
	if m.From == "me" || IsSystemSender(m.From) || kind == "incident" {
		return "", nil
	}
	// A kind the bus read from the first line isn't the sender's choice: such a message is only told to set it.
	declared := kind == "decision" && m.Meta["kind_source"] != "prefix"
	first, _, _ := strings.Cut(strings.TrimSpace(m.Content), "\n")
	looksLikeOne := (kind == "decision" && !declared) || strings.HasPrefix(strings.ToUpper(plainLine(first)), "DECISION:")
	if !declared && !looksLikeOne {
		return "", nil
	}
	raw, err := b.store.GetState(ctx, DecisionFormKey)
	cfg := ReadDecisionFormConfig(raw, err, b.log)
	if cfg.Mode == "off" || !slices.Contains(cfg.Owners, m.To) || slices.Contains(cfg.Owners, m.From) {
		return "", nil
	}
	var check formCheck
	switch {
	case declared:
		check = cfg.check(*m)
	case cfg.LintWrongKind:
		check.lint = []string{"wrong_kind"}
	default:
		return "", nil
	}
	// An urgent ask isn't held up by a resend: a p0 goes, warned, and is still recorded as incomplete.
	urgent := m.Priority == "p0"
	if len(check.missing) != 0 && cfg.Mode == "enforce" && !urgent {
		return "", decisionFormError(check.teach(m.To, false, false))
	}
	// A one-way decision waits for a reply, so a p0 that skips the refusal loses its deadline:
	// silence must never count as consent to something that can't be undone.
	dropped := cfg.Mode == "enforce" && urgent && slices.Contains(check.missing, noProceedAt) && m.Meta["proceed_at"] != ""
	if dropped {
		delete(m.Meta, "proceed_at")
	}
	if m.Meta == nil {
		m.Meta = make(map[string]string)
	}
	m.Meta["form"] = "ok"
	if len(check.lint) != 0 {
		m.Meta["form"] = "lint"
		m.Meta["form_lint"] = strings.Join(check.lint, ",")
	}
	if len(check.missing) != 0 {
		m.Meta["form"] = "incomplete"
		m.Meta["form_missing"] = strings.Join(check.missing, ",")
	}
	if !kindAware {
		return "", nil
	}
	var note []string
	if len(check.missing) != 0 {
		note = append(note, check.teach(m.To, true, urgent))
	}
	if dropped {
		note = append(note, "proceed_at removed: a one-way decision waits for a reply.")
	}
	if len(check.lint) != 0 {
		note = append(note, "form: "+strings.Join(formLintLabels(check.lint), " · "))
	}
	return strings.Join(note, "\n"), nil
}

type decisionFormError string

// IsDecisionFormError reports a send that the decision form refused, so the API can give it a code.
func IsDecisionFormError(err error) bool {
	var form decisionFormError
	return errors.As(err, &form)
}

func (e decisionFormError) Error() string { return string(e) }
func (e decisionFormError) Unwrap() error { return ErrInvalid }

const decisionTemplate = `DECISION: <choice>. Reply: yes | no
RECOMMEND: <answer>, because <why>
TARGET: <repo@sha | PR # | card | version>, as of <HH:MM ICT>
DOOR: one-way | two-way (<why>) · UNDO: <rollback, or "cannot be undone">
WAIT: holding, nothing happens until you reply | by <time ICT>, else <safe default>
CONFIDENCE: high | medium | low, resting on <claim>. GAPS: <unknowns>
PLAN: <full path of the plan file> | none, because <why> (a one-way door needs this line)`

func (check formCheck) teach(owner string, sent, urgent bool) string {
	display := strings.ToUpper(owner[:1]) + owner[1:]
	intro := "Not sent: a"
	switch {
	case sent && urgent:
		intro = "Sent (a p0 is never returned), but it needs the form:\nA"
	case sent:
		intro = "Sent, but in enforce mode this would be refused:\nA"
	}
	note := fmt.Sprintf("%s decision for %s must start with the decision block (skill decision-memo).", intro, owner)
	if missing := DecisionFormMissingFields(strings.Join(check.missing, ",")); len(missing) != 0 {
		note += " Missing: " + strings.Join(missing, ", ") + "."
	}
	if !sent {
		note += " " + display + " was not woken."
	}
	note += fmt.Sprintf("\nNot asking %s to decide (an answer, a result, an approval you pass on)? Send it as kind=result or fyi.", owner)
	if slices.Contains(check.missing, noProceedAt) || slices.Contains(check.missing, needsHolding) {
		note += "\nFor a one-way door, omit proceed_at and start WAIT with holding."
	}
	if slices.Contains(check.missing, "PLAN") {
		note += "\nPLAN links your plan by a web link or the file's full path, or says \"none, because\" and why. Put it on one line, directly under CONFIDENCE."
	}
	return note + "\n" + decisionTemplate
}

func DecisionFormMissingFields(value string) []string {
	var fields []string
	for field := range strings.SplitSeq(value, ",") {
		if formField.MatchString(field) && !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	return fields
}

// DecisionFormBadge is shared by the rendered MCP message and its push pointer.
func (m Message) DecisionFormBadge() string {
	status := m.Meta["form"]
	if status != "lint" && status != "incomplete" {
		return ""
	}
	var labels []string
	if status == "incomplete" {
		missing := strings.Split(m.Meta["form_missing"], ",")
		if fields := DecisionFormMissingFields(m.Meta["form_missing"]); len(fields) != 0 {
			labels = append(labels, "missing or invalid "+strings.Join(fields, ", "))
		}
		if slices.Contains(missing, noProceedAt) {
			labels = append(labels, "omit proceed_at for a one-way door")
		}
		if slices.Contains(missing, needsHolding) {
			labels = append(labels, "start WAIT with holding")
		}
	}
	labels = append(labels, formLintLabels(strings.Split(m.Meta["form_lint"], ","))...)
	if len(labels) == 0 {
		return ""
	}
	return "form: " + strings.Join(labels, " · ")
}

func formLintLabels(codes []string) []string {
	var labels []string
	var missingSections []string
	for _, code := range codes {
		key, data, _ := strings.Cut(code, "=")
		switch key {
		case "block_chars":
			if n, err := strconv.Atoi(data); err == nil && n > 0 {
				digits := strconv.Itoa(n)
				for i := len(digits) - 3; i > 0; i -= 3 {
					digits = digits[:i] + "," + digits[i:]
				}
				labels = append(labels, "block "+digits+" chars")
			}
		case "section":
			if slices.Contains(memoSections, data) {
				missingSections = append(missingSections, data)
			}
		case "target_pin":
			labels = append(labels, "TARGET not pinned")
		case "bundled":
			labels = append(labels, "more than one DECISION")
		case "not_urgent":
			labels = append(labels, "p1 marked not urgent")
		case "wrong_kind":
			labels = append(labels, "set kind=decision")
		}
	}
	if len(missingSections) != 0 {
		labels = append(labels, "one-way memo missing "+strings.Join(missingSections, ", "))
	}
	return labels
}
