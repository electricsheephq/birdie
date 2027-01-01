package bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

const (
	maxAbout     = 120
	maxGivenName = 48 // as long as the names bridges make
)

// Introduction is what a session says of itself: what it is for and, if it
// wants one, a readable name shown beside its address. Without a name it keeps
// the one it has. An empty About takes both away.
type Introduction struct {
	About string `json:"about"`
	Name  string `json:"name,omitempty"`
}

// Introduce stores what a session says of itself. It is only shown.
func (b *Bus) Introduce(ctx context.Context, agent, id string, in Introduction) (Session, error) {
	// A backtick would end the code span the directory shows it in.
	about, err := limited("about", strings.ReplaceAll(Plain(in.About), "`", "'"), maxAbout)
	if err != nil {
		return Session{}, err
	}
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
		// Shown without quotes, so nothing that could pass for more than a name.
		if !sessionPattern.MatchString(name) || len(name) > maxGivenName {
			return Session{}, fmt.Errorf("%w: nothing was changed: %q can't be a name; use up to %d letters, digits, dots and dashes, without spaces", ErrInvalid, name, maxGivenName)
		}
		roles, err := b.store.Roles(ctx)
		if err != nil {
			return Session{}, err
		}
		if slices.ContainsFunc(roles, func(r Role) bool { return strings.EqualFold(r.Name, name) }) {
			return Session{}, fmt.Errorf("%w: nothing was changed: %s is the name of a role, and only the owner gives roles; choose another name", ErrInvalid, name)
		}
	case about != "":
		name = s.GivenName
	}
	return b.store.SetIntroduction(ctx, agent, id, name, about)
}

// Plain is a text somebody wrote, on one line, without control or invisible
// characters and without birdie's own tag.
func Plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	return untag.Replace(strings.Join(strings.Fields(s), " "))
}
