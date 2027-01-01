package bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	maxAbout     = 120
	maxGivenName = 48 // as long as the names bridges make
)

// Introduction is what a session says of itself: what it is for and, if it
// wants one, the name others write to. Without a name it keeps the one it has.
// An empty About takes both away.
type Introduction struct {
	About string `json:"about"`
	Name  string `json:"name,omitempty"`
}

// Introduce stores what a session says of itself. It is only shown, and the
// name only adds an address: no role, default or setting goes by it.
func (b *Bus) Introduce(ctx context.Context, agent, id string, in Introduction) (Session, error) {
	about, err := line("about", in.About, maxAbout)
	if err != nil {
		return Session{}, err
	}
	// Two sessions that ask for one name at once don't both get it.
	b.introMu.Lock()
	defer b.introMu.Unlock()
	s, err := b.store.GetSession(ctx, agent, id)
	if errors.Is(err, ErrNotFound) {
		return Session{}, fmt.Errorf("%w: birdie doesn't know session %q of %s", ErrNotFound, id, agent)
	} else if err != nil {
		return Session{}, err
	}
	name := strings.TrimSpace(in.Name)
	switch {
	case about == "" && name != "":
		return Session{}, fmt.Errorf("%w: nothing was changed: say in about what this session is for, together with the name", ErrInvalid)
	case name != "":
		if err := b.nameFree(ctx, agent, id, name); err != nil {
			return Session{}, err
		}
	case about != "":
		name = s.GivenName
	}
	return b.store.SetIntroduction(ctx, agent, id, name, about)
}

// nameFree says why agent's session id can't be called name.
func (b *Bus) nameFree(ctx context.Context, agent, id, name string) error {
	if !sessionPattern.MatchString(name) || len(name) > maxGivenName {
		return fmt.Errorf("%w: nothing was changed: %q can't be a name; use up to %d letters, digits, dots and dashes, without spaces", ErrInvalid, name, maxGivenName)
	}
	roles, err := b.store.Roles(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(roles, func(r Role) bool { return strings.EqualFold(r.Name, name) }) {
		return fmt.Errorf("%w: nothing was changed: %s is the name of a role, and only the owner gives roles; choose another name", ErrInvalid, name)
	}
	now := b.now()
	known, err := b.store.RecentSessions(ctx, agent, now.Add(-SessionKeep))
	if err != nil {
		return err
	}
	for _, s := range known {
		if s.ID != id && (s.Live(now) || b.mayStillRun(s, now)) && slices.ContainsFunc([]string{s.Name, s.GivenName, s.ID}, func(taken string) bool { return strings.EqualFold(taken, name) }) {
			return fmt.Errorf("%w: nothing was changed: another running session of %s is called %s; choose another name", ErrInvalid, agent, name)
		}
	}
	return nil
}

// reportFollowing stores a session's report. If birdie didn't know the session,
// it takes over what the conversation before it, before, said of itself. One
// that birdie knew is an earlier conversation opened again, which speaks for
// itself.
func (b *Bus) reportFollowing(ctx context.Context, s Session, before string) error {
	var old Session
	if before != "" && before != s.ID {
		if _, err := b.store.GetSession(ctx, s.Agent, s.ID); errors.Is(err, ErrNotFound) {
			old, err = b.store.GetSession(ctx, s.Agent, before)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	if err := b.store.UpsertSession(ctx, s); err != nil || old.About == "" {
		return err
	}
	_, err := b.store.SetIntroduction(ctx, s.Agent, s.ID, old.GivenName, old.About)
	return err
}
