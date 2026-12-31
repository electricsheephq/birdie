package bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// MinFYIWait is the shortest fyi_wait, longer than any digest interval. The longest is HoldCeiling.
const MinFYIWait = time.Hour

// FYIWaitKey is the config key for an agent or one of its session names.
func FYIWaitKey(name string) string {
	if name == "" {
		return "fyi_wait"
	}
	return "fyi_wait:" + name
}

// ParseFYIWait reads an fyi_wait setting. Zero means off.
func ParseFYIWait(value string) (time.Duration, error) {
	if value == "off" {
		return 0, nil
	}
	wait, err := time.ParseDuration(value)
	if err != nil || wait < MinFYIWait || wait > HoldCeiling {
		return 0, fmt.Errorf("%w: fyi wait must be off, or a time from 1h to 12h", ErrInvalid)
	}
	return wait, nil
}

// FYIWait is how long held mail that needs nothing from its reader waits for other mail to go
// along with, counted from when it was sent. Zero, the default, means it starts a digest like any p3.
func (a Agent) FYIWait(name string) time.Duration {
	value := a.Config[FYIWaitKey(name)]
	if value == "" {
		value = a.Config[FYIWaitKey("")]
	}
	wait, err := ParseFYIWait(value)
	if err != nil {
		return 0
	}
	return wait
}

// fyiWait returns the effective setting, and whose mail it never holds.
func (b *Bus) fyiWait(ctx context.Context, a Agent, name string) (time.Duration, []string) {
	wait := a.FYIWait(name)
	if wait == 0 {
		return 0, nil
	}
	raw, err := b.store.GetState(ctx, DecisionFormKey)
	return wait, ReadDecisionFormConfig(raw, err, b.log).Owners
}

// fyiWaitFor is fyiWait for one of the agent's sessions, whose name it looks up only if it matters.
func (b *Bus) fyiWaitFor(ctx context.Context, a Agent, session string) (time.Duration, []string, error) {
	name := ""
	for key := range a.Config {
		if strings.HasPrefix(key, FYIWaitKey("")+":") {
			s, err := b.store.GetSession(ctx, a.Name, session)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return 0, nil, err
			}
			name = s.Name
			break
		}
	}
	wait, owners := b.fyiWait(ctx, a, name)
	return wait, owners, nil
}

// GoesAlong reports whether fyi_wait applies to m, whatever its age: a p3 that needs no reply, by
// the kind its sender chose. A kind read from the first line is a guess, and birdie picks a ring's.
func (f ClaimFilter) GoesAlong(m Message) bool {
	return f.FYIWait > 0 && m.Priority == "p3" && NeedsNoReply(m) && m.Meta["kind_source"] != "prefix" &&
		m.Meta[BoardRingKey] == "" && !PassesHold(m) && !slices.Contains(f.Owners, m.From)
}
