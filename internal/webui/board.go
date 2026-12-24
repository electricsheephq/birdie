package webui

import (
	"errors"
	"net/http"
	"strconv"

	"birdie/internal/bus"
)

// The board's rules are in the bus. The web app only reads it.

// reader is who the page reads as: the owner, signed in at this machine, who
// always reads. It isn't looked up, so no setting of the agent "me" can change that.
var reader = bus.Agent{Name: Me}

func (s *server) board(w http.ResponseWriter, r *http.Request) {
	list, err := s.Bus.Board(r.Context(), reader, bus.BoardFilter{State: r.URL.Query().Get("state")})
	s.boardAnswer(w, list, err)
}

func (s *server) searchBoard(w http.ResponseWriter, r *http.Request) {
	found, err := s.Bus.SearchBoard(r.Context(), reader, r.URL.Query().Get("q"))
	s.boardAnswer(w, found, err)
}

func (s *server) jobCard(w http.ResponseWriter, r *http.Request) {
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil {
		s.fail(w, http.StatusNotFound, "a job is named by its number, not "+strconv.Quote(r.PathValue("number")))
		return
	}
	card, err := s.Bus.Card(r.Context(), reader, number, r.URL.Query().Get("all") == "1")
	s.boardAnswer(w, card, err)
}

func (s *server) boardAnswer(w http.ResponseWriter, v any, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.Is(err, bus.ErrNotFound):
		s.fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, bus.ErrForbidden):
		s.fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, bus.ErrInvalid):
		s.fail(w, http.StatusBadRequest, err.Error())
	default:
		s.internal(w, err)
	}
}
