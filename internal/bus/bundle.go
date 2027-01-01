package bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A chat that many agents write to is torn out of its work by every letter. The owner can tag it with
// a time: its ordinary letters, p1 and unranked, then wait until the oldest is that old, and all go as
// one delivery. The store's positionGate decides that. Tagged chats lead others: what one of them
// ranks p1 for another doesn't wait, and takes along what does.

const (
	// BundleKey holds the tagged chats, as parseBundles reads them. Empty means none.
	BundleKey = "bundle"
	// BundleDeadline: a letter whose deadline comes before its bundle, or less than this after it, doesn't
	// wait. Later, its reader's silence wouldn't count; the minute covers a bundle that takes a moment.
	BundleDeadline = MinNotice + time.Minute
	// BundleFull: a bundle goes before its time once the letters that wait hold this much text, so
	// that no chat gets too much at once.
	BundleFull = 29_000
	maxBundles = 20
	minBundle  = time.Minute
	maxBundle  = 30 * time.Minute
)

// Bundle is a tagged chat: a session, or whoever holds Role. Typed is the time as the owner wrote it;
// 0 means that the chat leads, too, but gets its own letters one by one.
type Bundle struct {
	Role string
	Writer
	Typed string
	After time.Duration
}

// parseBundles reads entries such as lead=10m or AGENT#SESSION-ID=10m.
func parseBundles(entries []string) (list []Bundle, err error) {
	if len(entries) > maxBundles {
		return nil, fmt.Errorf("%w: at most %d chats can be tagged", ErrInvalid, maxBundles)
	}
	for _, entry := range entries {
		who, after, _ := strings.Cut(strings.TrimPrefix(entry, "@"), "=")
		d, err := time.ParseDuration(after)
		e, ok := Bundle{Role: who, Typed: after, After: d}, rolePattern.MatchString(who)
		if agent, id, chat := strings.Cut(who, "#"); chat {
			e.Role, e.Writer, ok = "", Writer{agent, id}, namePattern.MatchString(agent) && sessionPattern.MatchString(id)
		}
		if err != nil || !ok {
			return nil, fmt.Errorf("%w: %q should be a role or a chat's address, and a time, such as lead=10m", ErrInvalid, entry)
		}
		if d != 0 && (d < minBundle || d > maxBundle) {
			return nil, fmt.Errorf("%w: the time in %q must be from 1m to 30m, or 0", ErrInvalid, entry)
		}
		if slices.ContainsFunc(list, func(o Bundle) bool { return o.Role == e.Role && o.Writer == e.Writer }) {
			return nil, fmt.Errorf("%w: name %s once", ErrInvalid, who)
		}
		list = append(list, e)
	}
	return list, nil
}

// BundleSetting checks what the owner typed and returns it as BundleKey keeps it, each address as agent and session id.
func (b *Bus) BundleSetting(ctx context.Context, entries []string) (string, error) {
	kept := slices.Clone(entries)
	for i, entry := range entries {
		who, after, _ := strings.Cut(entry, "=")
		if !strings.ContainsAny(who, "/#") {
			continue
		}
		if !strings.Contains(who, "/") {
			who = strings.Replace(who, "#", "/", 1)
		}
		addr, err := ParseAddress(who)
		if err != nil {
			return "", err
		}
		a, err := b.store.GetAgent(ctx, addr.Agent)
		if err != nil || addr.Node != "" {
			return "", fmt.Errorf("%w: no agent of %s on this machine", ErrNotFound, who)
		}
		s, others, err := b.findSession(ctx, a, addr)
		if err == nil && len(others) > 0 {
			err = fmt.Errorf("%w: several running sessions are named %s; give the whole address of one", ErrInvalid, who)
		}
		if err != nil {
			return "", err
		}
		kept[i] = a.Name + "#" + s.ID + "=" + after
	}
	list, err := parseBundles(kept)
	if err != nil {
		return "", err
	}
	roles, err := b.store.Roles(ctx)
	for _, e := range list {
		if _, ok := findRole(roles, e.Role); err == nil && e.Role != "" && !ok {
			err = unknownRole(e.Role, roles)
		}
	}
	return strings.Join(kept, " "), err
}

// Bundles is which chats the owner tagged, each role with its holder now, if it has one.
func (b *Bus) Bundles(ctx context.Context) ([]Bundle, error) {
	raw, err := b.store.GetState(ctx, BundleKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	list, err := parseBundles(strings.Fields(raw))
	if err != nil || len(list) == 0 {
		return nil, err
	}
	roles, err := b.store.Roles(ctx)
	for i := range list {
		if r, ok := findRole(roles, list[i].Role); ok {
			list[i].Writer = Writer{r.Agent, r.Session}
		}
	}
	return list, err
}

// bundleOf is how old a chat's letters get before they go together, or zero without a tag, and the other
// tagged chats, whose p1 doesn't wait. Of two tags the shorter time counts, so also 0.
func (b *Bus) bundleOf(ctx context.Context, agent, session string) (after time.Duration, leads []Writer, err error) {
	list, err := b.Bundles(ctx)
	if errors.Is(err, ErrInvalid) {
		b.log.Error("read whose letters go together; birdie bundle sets it anew", "err", err)
		err = nil // a setting nobody can read must not stop the mail
	}
	tagged := false
	for _, e := range list {
		switch {
		case e.Session == "" || session == "":
		case e.Writer != (Writer{agent, session}):
			leads = append(leads, e.Writer)
		case !tagged || e.After < after:
			after, tagged = e.After, true
		}
	}
	return after, leads, err
}
