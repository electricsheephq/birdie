package bus

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

type DecisionMessage struct {
	Message
	Seq int64
}

type DecisionAsk struct {
	DecisionMessage
	Ask, ReplyOptions, Recommend, Target, Door, Undo, Wait, Confidence, Gaps, Form string
}

type DecisionReply struct {
	DecisionMessage
	Verdict, Approved, NotApproved, LogTag string
	VerdictParsed                          bool
}

var (
	gapsCue       = regexp.MustCompile(`(?i)\bgaps:\s*`)
	verdictTarget = regexp.MustCompile(`[ \t]+@[ \t]+`)
)

func decisionAsk(m DecisionMessage, cfg DecisionFormConfig) DecisionAsk {
	block := readDecisionBlock(m.Content)
	fields := block.fields
	ask, options := fields["DECISION"], ""
	if cue := replyCue.FindStringIndex(ask); cue != nil {
		_, options, _ = strings.Cut(ask[cue[0]:], ":")
		ask = strings.TrimSpace(ask[:cue[0]])
	}
	if ask == "" {
		ask, _, _ = strings.Cut(strings.TrimSpace(m.Content), "\n")
	}
	door := fields["DOOR"]
	if inline := undoOnDoor.FindStringIndex(door); inline != nil {
		door = strings.TrimRight(door[:inline[0]], " \t·;|")
	}
	confidence, gaps := fields["CONFIDENCE"], fields["GAPS"]
	if cue := gapsCue.FindStringIndex(confidence); cue != nil {
		if gaps == "" {
			gaps = strings.TrimSpace(confidence[cue[1]:])
		}
		confidence = strings.TrimSpace(confidence[:cue[0]])
	}
	form := m.Meta["form"]
	switch form {
	case "ok", "lint", "incomplete":
	default:
		check := cfg.checkBlock(m.Message, block)
		switch {
		case len(check.missing) > 0:
			form = "incomplete"
		case len(check.lint) > 0:
			form = "lint"
		default:
			form = "ok"
		}
	}
	return DecisionAsk{
		DecisionMessage: m, Ask: strings.TrimSpace(ask), ReplyOptions: strings.TrimSpace(options),
		Recommend: fields["RECOMMEND"], Target: fields["TARGET"], Door: door, Undo: fields["UNDO"],
		Wait: fields["WAIT"], Confidence: confidence, Gaps: gaps, Form: form,
	}
}

func decisionReply(m DecisionMessage) DecisionReply {
	reply := DecisionReply{DecisionMessage: m}
	first, _, _ := strings.Cut(m.Content, "\n")
	name, value, _ := strings.Cut(unbold(first), ":")
	if split := verdictTarget.FindStringIndex(value); strings.EqualFold(name, "decision") && split != nil {
		verdict, target := strings.TrimSpace(value[:split[0]]), strings.TrimSpace(value[split[1]:])
		if verdict != "" && target != "" {
			reply.Verdict, reply.VerdictParsed = verdict, true
		}
	}
	if !reply.VerdictParsed {
		first = strings.TrimSuffix(first, "\r")
		runes := []rune(first)
		if len(runes) > 200 {
			first = string(runes[:200])
		}
		reply.Verdict = first
	}
	for line := range strings.SplitSeq(m.Content, "\n") {
		name, value, _ := strings.Cut(unbold(line), ":")
		value = strings.TrimSpace(value)
		switch strings.ToUpper(name) {
		case "APPROVED":
			if reply.Approved == "" {
				reply.Approved = value
			}
		case "NOT APPROVED":
			if reply.NotApproved == "" {
				reply.NotApproved = value
			}
		case "LOG":
			tag := strings.ToLower(value)
			if reply.LogTag == "" && (tag == "rule" || tag == "adr") {
				reply.LogTag = tag
			}
		}
	}
	return reply
}

// RunDecisionLog catches up in storage order, including across a restart. The
// send path only signals the worker, so indexing can retry on its own.
func (b *Bus) RunDecisionLog(ctx context.Context) {
	var after int64
	for ctx.Err() == nil {
		next, err := b.indexDecisionBatch(ctx, after)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.log.Warn("could not write decision log", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		} else if next == after {
			select {
			case <-ctx.Done():
			case <-b.decisionKick:
			}
		}
		after = next
	}
}

func (b *Bus) indexDecisionBatch(ctx context.Context, after int64) (int64, error) {
	rows, err := b.store.DecisionMessages(ctx, after, 32)
	if err != nil || len(rows) == 0 {
		return after, err
	}
	raw, readErr := b.store.GetState(ctx, DecisionFormKey)
	cfg := ReadDecisionFormConfig(raw, readErr, b.log)
	for _, m := range rows {
		switch {
		case slices.Contains(cfg.Owners, m.From):
			err = b.store.AnswerDecision(ctx, decisionReply(m))
		case m.Meta["kind"] == "decision" && slices.Contains(cfg.Owners, m.To):
			err = b.store.InsertDecision(ctx, decisionAsk(m, cfg))
		}
		if err != nil {
			return after, fmt.Errorf("message %s: %w", m.ID, err)
		}
		after = m.Seq
	}
	return after, nil
}
