package bus_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// The good example in decision-memo §5.
const goodDecision = `DECISION: Allow 3 sequential online backups of Eva's lcm.db (4.66 GB each, one on disk at a time) for the v0.32.1-rc1 canary. Reply: yes | no
RECOMMEND: yes, because bar 6 (#1674) can't be read without a pre-install count, and deleting each copy at once keeps about 60 GiB free.
TARGET: lcm-x @ b324bb94 (rc1 + stamps + leaf-budget + citation dates) on profile eva, as of 08:15 ICT
DOOR: two-way (bends the 75 GiB store-copy floor) · UNDO: no copy is kept; skip the remaining readings.
WAIT: holding, no BEFORE line or install until you reply.
CONFIDENCE: high, resting on the copy size and one-at-a-time deletion. GAPS: other lanes' disk use during the day.
PROBLEM: 65 GiB free (checked), under the 75 GiB floor for store copies.
OPTIONS: A) yes: copy, count, delete at 0, 12 and 24 h. B) no: hold the canary until 75 GiB, or skip bar 6.
RISK: other lanes may push free space under the floor mid-canary; then a reading is skipped, never forced.
COST & RULE: ~4.7 GB temporary disk, ~2 min per copy · exception to the 75 GiB rule.
SCOPE: On yes: three copies, counts and hashes only, each deleted at once. Won't: write to the live store or keep a copy. Read: plugins/lcmx/STATUS.md`

func withoutFormLine(text, field string) string {
	lines := strings.Split(text, "\n")
	return strings.Join(slices.DeleteFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, field+":")
	}), "\n")
}

func TestDecisionFormWarnsAndStoresEachMissingField(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	ctx := t.Context()
	for _, field := range bus.DefaultDecisionFormConfig().Required {
		t.Run(field, func(t *testing.T) {
			content := withoutFormLine(goodDecision, field)
			switch field {
			case "DOOR":
				content = strings.Replace(goodDecision, "DOOR: two-way (bends the 75 GiB store-copy floor) · ", "", 1)
			case "UNDO":
				content = strings.Replace(goodDecision, " · UNDO: no copy is kept; skip the remaining readings.", "", 1)
			}
			m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: content, KindAware: true})
			if err != nil || m.Meta["form"] != "incomplete" || m.Meta["form_missing"] != field ||
				!strings.Contains(m.Note, "Sent, but in enforce mode this would be refused:") ||
				!strings.Contains(m.Note, "Send it as kind=result or fyi.") ||
				!strings.Contains(m.Note, "DECISION: <choice>. Reply: yes | no") {
				t.Fatalf("send: %+v, %v", m, err)
			}
			stored, err := st.GetMessage(ctx, m.ID)
			if err != nil || !maps.Equal(m.Meta, stored.Meta) || stored.Content != content {
				t.Fatalf("stored decision: %+v, %v", stored, err)
			}
		})
	}
	got, err := b.Receive(ctx, "eva", "", 0)
	if err != nil || len(got) != len(bus.DefaultDecisionFormConfig().Required) {
		t.Fatalf("warn inbox: %d messages, %v", len(got), err)
	}
}

func TestDecisionFormReadsTheBlockAndAcceptsTheMemoExample(t *testing.T) {
	b, st := newBus(t)
	addAgent(t, st, "eva", nil)
	ctx := t.Context()
	variant := strings.NewReplacer(
		"DECISION:", "   **decision:**", "Reply:", "**reply:**",
		"RECOMMEND:", "**recommend**:", "TARGET:", " **target:**",
		" · UNDO:", "\n  **undo:**", "CONFIDENCE:", "\t**confidence:**",
	).Replace(goodDecision)
	for _, text := range []string{goodDecision, variant} {
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: text})
		if err != nil || m.Meta["form"] != "ok" || m.DecisionFormBadge() != "" {
			t.Fatalf("valid decision: %+v, %v", m, err)
		}
	}
	for _, delimiter := range []string{" **problem:**", "OPTIONS:", "RISK:", "COST & RULE:", "SCOPE:", "--- detail"} {
		block, _, _ := strings.Cut(withoutFormLine(goodDecision, "TARGET"), "\nPROBLEM:")
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: block + "\n" + delimiter + "\nTARGET: #37"})
		if err != nil || m.Meta["form_missing"] != "TARGET" || strings.Contains(m.Note, "form") {
			t.Errorf("%s: %+v, %v", delimiter, m, err)
		}
	}
	for field, replace := range map[string][2]string{
		"DECISION": {"Reply: yes | no", "Reply: "}, "RECOMMEND": {"RECOMMEND: yes", "PLAN: yes"},
		"DOOR": {"DOOR: two-way", "DOOR: sideways"}, "CONFIDENCE": {"CONFIDENCE: high", "CONFIDENCE: unknown"},
	} {
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: strings.Replace(goodDecision, replace[0], replace[1], 1)})
		if err != nil || m.Meta["form_missing"] != field {
			t.Errorf("invalid %s: %v, %v", field, m.Meta, err)
		}
	}
}

func TestDecisionFormOnlyChangesEligibleOwnerMail(t *testing.T) {
	b, st := newBus(t)
	ctx := t.Context()
	for _, agent := range []string{"eva", "bob", "alice", "alex"} {
		addAgent(t, st, agent, nil)
	}
	inputs := []struct{ from, to, kind, text string }{
		{"eva", "alex", "decision", "approve"},
		{"alex", "eva", "decision", "approve"},
		{"me", "eva", "decision", "approve"},
		{bus.SystemSender, "eva", "decision", "approve"},
		{bus.LegacySystemSender, "eva", "decision", "approve"},
		{"alice", "bob", "decision", "approve"},
		{"alice", "eva", "incident", "DECISION: act immediately"},
		{"alice", "eva", "fyi", "update"},
		{"alice", "eva", "", "update"},
	}
	for i, tc := range inputs {
		in := bus.SendInput{To: tc.to, Content: tc.text, Kind: tc.kind, KindAware: true, Meta: map[string]string{"context": "test"}}
		setFormState(t, st, `{"mode":"off","owners":["eva","alex"]}`)
		off, err := b.Send(ctx, tc.from, in)
		if err != nil {
			t.Fatal(err)
		}
		setFormState(t, st, `{"mode":"enforce","owners":["eva","alex"]}`)
		on, err := b.Send(ctx, tc.from, in)
		if err != nil || !maps.Equal(on.Meta, off.Meta) || on.Note != off.Note {
			t.Errorf("case %d changed: enabled %+v, %v; off %+v", i, on, err, off)
		}
	}
	m, err := b.Send(ctx, "alice", bus.SendInput{To: "alex", Kind: "decision", Content: goodDecision})
	if err != nil || m.Meta["form"] != "ok" {
		t.Fatalf("configured owner: %+v, %v", m, err)
	}
	_, err = b.Send(ctx, "alice", bus.SendInput{To: "alex", Kind: "decision", Content: "approve"})
	if !errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "Alex was not woken.") {
		t.Fatalf("configured owner refusal: %v", err)
	}
	setFormState(t, st, `{"mode":"off"}`)
	m, err = b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: "approve", KindAware: true})
	if err != nil || m.Meta["form"] != "" || strings.Contains(m.Note, "decision-memo") {
		t.Fatalf("off mode: %+v, %v", m, err)
	}
}

func TestOneWayDecisionCanNeverProceedOnSilenceWhenConfigured(t *testing.T) {
	b, st := newBus(t)
	ctx := t.Context()
	addAgent(t, st, "eva", nil)
	oneWay := strings.Replace(goodDecision, "DOOR: two-way", "PLAN: none, because it is one step.\nDOOR: one-way", 1)
	byTime := strings.Replace(oneWay, "WAIT: holding", "WAIT: by 08:30 ICT", 1)
	for _, in := range []bus.SendInput{
		{Content: byTime},
		{Content: oneWay, ProceedAt: time.Now().Add(time.Hour).Format(time.RFC3339)},
	} {
		in.To, in.Kind, in.KindAware = "eva", "decision", true
		setFormState(t, st, `{"mode":"enforce"}`)
		if _, err := b.Send(ctx, "alice", in); !errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "omit proceed_at and start WAIT with holding") {
			t.Fatalf("one-way enforce: %v", err)
		}
		setFormState(t, st, `{"mode":"warn"}`)
		if m, err := b.Send(ctx, "alice", in); err != nil || m.Meta["form"] != "incomplete" || !strings.Contains(m.Note, "would be refused") {
			t.Fatalf("one-way warn: %+v, %v", m, err)
		}
		setFormState(t, st, `{"mode":"enforce","one_way_needs_holding":false}`)
		if m, err := b.Send(ctx, "alice", in); err != nil || m.Meta["form"] != "ok" {
			t.Fatalf("one-way check disabled: %+v, %v", m, err)
		}
	}
}

func TestDecisionFormLintNeverRefusesAndEachLintCanBeDisabled(t *testing.T) {
	b, st := newBus(t)
	ctx := t.Context()
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	for _, tc := range []struct{ setting, kind, priority, text, badge string }{
		{"lint_block_chars", "decision", "", strings.Replace(goodDecision, "\nPROBLEM", "\n"+strings.Repeat("界", 1500)+"\nPROBLEM", 1), " chars"},
		{"lint_one_way_sections", "decision", "", withoutFormLine(strings.Replace(goodDecision, "DOOR: two-way", "PLAN: none, because it is one step.\nDOOR: one-way", 1), "RISK"), "one-way memo missing RISK"},
		{"lint_target_pin", "decision", "", strings.Replace(goodDecision, "b324bb94", "main", 1), "TARGET not pinned"},
		{"lint_bundled", "decision", "", goodDecision + "\nDECISION: a second choice", "more than one DECISION"},
		{"lint_not_urgent", "decision", "p1", goodDecision + "\nNo Hurry", "p1 marked not urgent"},
		{"lint_wrong_kind", "fyi", "", goodDecision, "set kind=decision"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			setFormState(t, st, `{"mode":"enforce"}`)
			in := bus.SendInput{To: "eva", Kind: tc.kind, Content: tc.text, Priority: tc.priority, KindAware: true}
			m, err := b.Send(ctx, "alice", in)
			if err != nil || m.Meta["form"] != "lint" || !strings.Contains(m.DecisionFormBadge(), tc.badge) || !strings.Contains(m.Note, tc.badge) {
				t.Fatalf("lint: %+v, %v; badge %q", m, err, m.DecisionFormBadge())
			}
			setFormState(t, st, `{"mode":"enforce","`+tc.setting+`":false}`)
			m, err = b.Send(ctx, "alice", in)
			if err != nil || m.DecisionFormBadge() != "" || m.Meta["form_lint"] != "" {
				t.Fatalf("disabled lint: %+v, %v", m, err)
			}
		})
	}
	t.Run("custom phrase", func(t *testing.T) {
		setFormState(t, st, `{"mode":"enforce","not_urgent_phrases":["when you have time"]}`)
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Priority: "p1", Content: goodDecision + "\nWHEN YOU HAVE TIME"})
		if err != nil || m.Meta["form_lint"] != "not_urgent" {
			t.Fatalf("configured phrase: %+v, %v", m, err)
		}
	})
}

func TestAOneWayDecisionNamesItsPlanOrSaysWhyThereIsNone(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1 // it sends more than the guard allows
	ctx := t.Context()
	addAgent(t, st, "eva", nil)
	oneWay := strings.Replace(goodDecision, "DOOR: two-way", "DOOR: one-way", 1)
	withPlan := func(line string) string { return strings.Replace(oneWay, "\nPROBLEM:", "\n"+line+"\nPROBLEM:", 1) }
	send := func(config, text string) (bus.Message, error) {
		setFormState(t, st, config)
		return b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: text, KindAware: true})
	}
	for text, want := range map[string]bool{
		goodDecision:                                            true, // a two-way door needs none
		oneWay:                                                  false,
		oneWay + "\nPLAN: /srv/plans/backup.md":                 false, // below the block
		withPlan("PLAN:"):                                       false,
		withPlan("PLAN: none"):                                  false,
		withPlan("PLAN: none, because"):                         false,
		withPlan("PLAN: see above and/or ask me"):               false,
		withPlan("PLAN: <full path>"):                           false,
		withPlan("PLAN: none, because <why>"):                   false,
		withPlan("PLAN: none, because <5 minutes are left"):     true,
		withPlan("PLAN: ไฟล์/backup.md"):                        false, // relative, and ends in a mark
		withPlan("PLAN: 計画/backup.md"):                          false, // relative
		withPlan("PLAN: file:///srv/My plans/backup.md"):        true,
		withPlan("PLAN: [the plan](HTTPS://example.com/7)"):     true,
		withPlan("PLAN: /srv/plans/backup.md"):                  true,
		withPlan("- **PLAN:** `~/plans/backup.md` (section 2)"): true,
		withPlan("PLAN: [the plan](/srv/plans/backup.md)"):      true,
		withPlan("PLAN: ~/.claude/plans/backup.md"):             true,
		withPlan("PLAN: \"none, because\" it is one step."):     true,
		withPlan("PLAN: none, because 手順は一つだけ"):                 true,
		withPlan("PLAN: /srv/計画/backup.md"):                     true,
		withPlan("PLAN: /計画/backup.md"):                         true,
		withPlan("PLAN: no plan, because it is one step."):      true,
		withPlan("PLAN: \"none, because\""):                     false,
		withPlan("PLAN: https://example.com/plans/7"):           true,
		withPlan("PLAN: none, because it is one step."):         true,
		withPlan("PLAN: None - because it is one step."):        true,
	} {
		m, err := send(`{"mode":"enforce"}`, text)
		if want && (err != nil || m.Meta["form"] != "ok") ||
			!want && (!errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "Missing: PLAN.") || !strings.Contains(err.Error(), "full path")) {
			t.Errorf("want accepted %v: %+v, %v\n%s", want, m.Meta, err, text)
		}
	}
	if m, err := send(`{"mode":"warn"}`, oneWay); err != nil || m.Meta["form_missing"] != "PLAN" || m.DecisionFormBadge() != "form: missing or invalid PLAN" {
		t.Errorf("warn: %+v, %v", m, err)
	}
	setFormState(t, st, `{"mode":"enforce"}`)
	if m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: oneWay, Priority: "p0", KindAware: true}); err != nil ||
		m.Meta["form_missing"] != "PLAN" || !strings.Contains(m.Note, "a p0 is never returned") {
		t.Errorf("p0: %+v, %v", m, err)
	}
	if m, err := send(`{"mode":"enforce","one_way_needs_plan":false}`, oneWay); err != nil || m.Meta["form"] != "ok" {
		t.Errorf("switched off: %+v, %v", m, err)
	}
	if _, err := send(`{"mode":"enforce","required":["PLAN"]}`, goodDecision); err == nil || !strings.Contains(err.Error(), "Missing: PLAN.") {
		t.Errorf("required for every decision: %v", err)
	}
}

func TestRequiredDecisionFieldsCanBeAddedOrRemoved(t *testing.T) {
	b, st := newBus(t)
	ctx := t.Context()
	addAgent(t, st, "eva", nil)
	setFormState(t, st, `{"mode":"enforce","required":["evidence"]}`)
	for text, want := range map[string]bool{"update": false, "**Evidence:** checked on a copy": true} {
		m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Content: text})
		if want && (err != nil || m.Meta["form"] != "ok") ||
			!want && (!errors.Is(err, bus.ErrInvalid) || !strings.Contains(err.Error(), "Missing: EVIDENCE.")) {
			t.Errorf("%q: %+v, %v", text, m, err)
		}
	}
}

type unreadableDecisionForm struct{ bus.Store }

func (s unreadableDecisionForm) GetState(ctx context.Context, key string) (string, error) {
	if key == bus.DecisionFormKey {
		return "", errors.New("unreadable test state")
	}
	return s.Store.GetState(ctx, key)
}

func TestBadDecisionFormConfigFallsBackToWarn(t *testing.T) {
	_, st := newBus(t)
	addAgent(t, st, "eva", nil)
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	send := func(b *bus.Bus) {
		t.Helper()
		m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Kind: "decision", Content: "approve", KindAware: true})
		if err != nil || m.Meta["form"] != "incomplete" || !strings.Contains(m.Note, "would be refused") ||
			!strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "decision form config") {
			t.Fatalf("fail-open send: %+v, %v, log: %s", m, err, &log)
		}
		log.Reset()
	}
	for _, invalid := range []string{`{"mode":`, `null`, `{"mode":"broken"}`, `{"mode":"enforce","block_chars":-1}`, `{"mode":"enforce","owners":null}`, `{"mode":"enforce","lint_typo":false}`} {
		setFormState(t, st, invalid)
		send(bus.New(st, logger))
	}
	send(bus.New(unreadableDecisionForm{st}, logger))
}

func setFormState(t *testing.T, st interface {
	SetState(context.Context, string, string) error
}, value string) {
	t.Helper()
	if err := st.SetState(t.Context(), bus.DecisionFormKey, value); err != nil {
		t.Fatal(err)
	}
}

func TestUndoOnTheDoorLineCountsWhateverSeparatesIt(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	for _, sep := range []string{" · ", "; ", " | ", " - ", ", "} {
		content := strings.Replace(goodDecision, " · UNDO:", sep+"UNDO:", 1)
		m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Kind: "decision", Content: content, KindAware: true})
		if err != nil || m.Meta["form"] != "ok" {
			t.Errorf("separator %q: form %q, missing %q, %v", sep, m.Meta["form"], m.Meta["form_missing"], err)
		}
	}
}

func TestAWordStartingWithCostDoesNotEndTheBlock(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	content := strings.Replace(goodDecision, "CONFIDENCE:", "Costly to delay, so asking now.\nCONFIDENCE:", 1)
	m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Kind: "decision", Content: content, KindAware: true})
	if err != nil || m.Meta["form"] != "ok" {
		t.Errorf("form %q, missing %q, %v", m.Meta["form"], m.Meta["form_missing"], err)
	}
}

func TestAMessageWithoutAKindIsOnlyToldToSetItEvenInEnforce(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	if err := st.SetState(t.Context(), bus.DecisionFormKey, `{"mode":"enforce"}`); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"DECISION: yes, merged PR #5", "**Decision:** go with A", "Decision - go with A"} {
		m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Content: text, KindAware: true})
		if err != nil || m.Meta["form"] != "lint" || m.Meta["form_lint"] != "wrong_kind" || m.Meta["form_missing"] != "" {
			t.Errorf("%q: %v, %v", text, m.Meta, err)
		}
	}
}

func TestRequiredCanOnlyNameFieldsTheBlockCanHold(t *testing.T) {
	for _, field := range []string{"PROBLEM", "OPTIONS", "RISK", "SCOPE", "COST", "COST & RULE", "GAPS"} {
		if _, err := bus.DefaultDecisionFormConfig().WithSetting("required", "DECISION,"+field); err == nil {
			t.Errorf("required %s was accepted, but the block can never hold it", field)
		}
	}
	if _, err := bus.DefaultDecisionFormConfig().WithSetting("required", "DECISION,TARGET"); err != nil {
		t.Errorf("a satisfiable list was refused: %v", err)
	}
}

func TestFieldLinesMayCarryMarkdownListAndHeadingMarks(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	for name, replace := range map[string]*strings.Replacer{
		"bullets":          strings.NewReplacer("\nRECOMMEND:", "\n- RECOMMEND:", "\nTARGET:", "\n* TARGET:"),
		"heading":          strings.NewReplacer("DECISION:", "## DECISION:"),
		"numbers":          strings.NewReplacer("\nRECOMMEND:", "\n1. RECOMMEND:", "\nTARGET:", "\n2) TARGET:"),
		"underline":        strings.NewReplacer("WAIT:", "__WAIT:__"),
		"italic":           strings.NewReplacer("TARGET:", "*TARGET:*"),
		"full-width colon": strings.NewReplacer("WAIT:", "WAIT："),
	} {
		m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Kind: "decision", Content: replace.Replace(goodDecision)})
		if err != nil || m.Meta["form"] != "ok" {
			t.Errorf("%s: form %q, missing %q, %v", name, m.Meta["form"], m.Meta["form_missing"], err)
		}
	}
}

func TestALineNamedLikeASectionAboveTheBlockDoesNotEndIt(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	for _, above := range []string{"- Risk: low\n", "Scope: one repo\n\n"} {
		m, err := b.Send(t.Context(), "alice", bus.SendInput{To: "eva", Kind: "decision", Content: above + goodDecision})
		if err != nil || m.Meta["form"] != "ok" {
			t.Errorf("%q above: form %q, missing %q, %v", above, m.Meta["form"], m.Meta["form_missing"], err)
		}
	}
}

func TestEnforceModeWarnsAndDeliversAP0DecisionWithoutTheForm(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	ctx := t.Context()
	setFormState(t, st, `{"mode":"enforce","owners":["eva"]}`)
	content := withoutFormLine(goodDecision, "WAIT")
	m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Priority: "p0", Content: content, KindAware: true})
	if err != nil || m.Priority != "p0" || m.Meta["form"] != "incomplete" || m.Meta["form_missing"] == "" ||
		!strings.Contains(m.Note, "Sent (a p0 is never returned), but it needs the form:") {
		t.Fatalf("p0 in enforce mode = %+v, %v; want delivered, warned and recorded incomplete", m, err)
	}
	for _, priority := range []string{"p1", "p3", ""} {
		_, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Priority: priority, Content: content, KindAware: true})
		if !bus.IsDecisionFormError(err) {
			t.Errorf("%q in enforce mode: %v; want refused", priority, err)
		}
	}
}

func TestAP0OneWayDecisionInEnforceModeLosesItsDeadline(t *testing.T) {
	b, st := newBus(t)
	b.LoopLimit = -1
	addAgent(t, st, "eva", nil)
	ctx := t.Context()
	oneWay := strings.Replace(goodDecision, "DOOR: two-way (bends the 75 GiB store-copy floor)", "DOOR: one-way (the copies can't be recalled)", 1)
	at := time.Now().Add(time.Hour).Format(time.RFC3339)
	setFormState(t, st, `{"mode":"enforce","owners":["eva"]}`)
	m, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Priority: "p0", Content: oneWay, ProceedAt: at, KindAware: true})
	if err != nil || m.Meta["proceed_at"] != "" || !m.ProceedAt().IsZero() || m.Meta["form"] != "incomplete" ||
		!strings.Contains(m.Note, "proceed_at removed: a one-way decision waits for a reply.") {
		t.Fatalf("one-way p0 with proceed_at in enforce mode = %+v, %v; want delivered without its deadline", m, err)
	}
	if _, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Priority: "p1", Content: oneWay, ProceedAt: at, KindAware: true}); !bus.IsDecisionFormError(err) {
		t.Fatalf("one-way p1 with proceed_at in enforce mode: %v; want refused", err)
	}
	setFormState(t, st, `{"mode":"warn","owners":["eva"]}`)
	w, err := b.Send(ctx, "alice", bus.SendInput{To: "eva", Kind: "decision", Priority: "p0", Content: withoutFormLine(goodDecision, "WAIT"), KindAware: true})
	if err != nil || strings.Contains(w.Note, "would be refused") || !strings.Contains(w.Note, "a p0 is never returned") {
		t.Fatalf("warn-mode p0 note = %q, %v", w.Note, err)
	}
}
