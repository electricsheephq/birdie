package mcpserver

import (
	"context"
	"errors"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
	"birdie/internal/show"
)

// directory answers list_agents for session.
func (s *Server) directory(ctx context.Context, a toolArgs, session string) (string, error) {
	list := s.c.Agents
	if a.All {
		list = s.c.AgentsAndClosed
	}
	agents, err := list(ctx)
	if err != nil {
		return "", err
	}
	roles, err := s.c.Roles(ctx)
	var refused *client.APIError
	if err != nil && !errors.Is(err, client.ErrNoBoard) && !errors.As(err, &refused) {
		return "", err
	}
	// An older daemon has no roles, and an agent run by a remote service may
	// not read them.
	d := show.Directory{Agents: agents, Roles: roles, Query: a.Query, All: a.All, Tools: true, Now: time.Now(),
		Self: bus.Writer{Agent: s.name, Session: session}}
	return d.Text(), nil
}

// introduce stores what the conversation that makes the call says of itself.
func (s *Server) introduce(ctx context.Context, a toolArgs, id string, conv uint64) any {
	if a.About == nil {
		return toolText("about is required: say in one line what this session is for.", true)
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	h := s.currentHost()
	if h == nil || id == "" {
		return toolText("Birdie has no session for this call, so nothing was changed. Use introduce from a running session.", true)
	}
	// The daemon may not have heard of this conversation yet. If it has, one more report would
	// make it look active, and the default for mail to the agent alone.
	if s.c.Session() != id || !s.reported {
		s.syncSessionLocked(context.WithoutCancel(ctx), h)
	}
	if s.check(id, conv) != nil {
		return toolText("The conversation changed during this call, so nothing was changed. Try again.", true)
	}
	session, err := s.c.Introduce(ctx, id, bus.Introduction{About: *a.About, Name: a.Name})
	switch {
	case err != nil:
		return toolText(err.Error(), true)
	case session.About == "":
		return toolText("Taken back. list_agents shows neither a text nor a name of yours now.", false)
	}
	text := show.OfItself(session.About)
	if session.GivenName != "" {
		text = session.GivenName + " · " + text
	}
	return toolText("Stored. In list_agents others now read beside your address: "+text, false)
}
