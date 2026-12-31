package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"birdie/internal/bus"
)

// The board's rules are in the bus. No route sets a role.
func (s *server) boardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/board", s.auth(s.board))
	mux.HandleFunc("GET /v1/board/search", s.auth(s.searchBoard))
	mux.HandleFunc("GET /v1/board/{number}", s.auth(s.jobCard))
	mux.HandleFunc("POST /v1/board", s.auth(s.openJob))
	mux.HandleFunc("POST /v1/board/{number}", s.auth(s.setJob))
	mux.HandleFunc("POST /v1/board/{number}/posts", s.auth(s.postToJob))
	mux.HandleFunc("POST /v1/board/{number}/decisions", s.auth(s.decide))
	mux.HandleFunc("GET /v1/roles", s.auth(s.roles))
}

// maxBoardBody is far beyond what the board's limits let through.
const maxBoardBody = 1 << 20

func (s *server) board(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	q := r.URL.Query()
	list, err := s.b.Board(r.Context(), a, bus.BoardFilter{
		Repo: q.Get("repo"), Issue: q.Get("issue"), Owner: q.Get("owner"), State: q.Get("state"), All: q.Get("all") == "1"})
	s.answer(w, http.StatusOK, list, err)
}

func (s *server) searchBoard(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	found, err := s.b.SearchBoard(r.Context(), a, r.URL.Query().Get("q"))
	s.answer(w, http.StatusOK, found, err)
}

func (s *server) jobCard(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	number, err := jobNumber(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	card, err := s.b.Card(r.Context(), a, number, r.URL.Query().Get("all") == "1")
	s.answer(w, http.StatusOK, card, err)
}

func (s *server) roles(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	roles, err := s.b.Roles(r.Context(), a)
	s.answer(w, http.StatusOK, map[string]any{"roles": roles}, err)
}

func (s *server) openJob(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.CardInput
	if err := boardBody(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.b.OpenJob(r.Context(), a, in)
	s.answer(w, http.StatusCreated, res, err)
}

func (s *server) setJob(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.CardInput
	number, err := jobNumber(r)
	if err == nil {
		err = boardBody(w, r, &in)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.b.SetJob(r.Context(), a, number, in)
	s.answer(w, http.StatusOK, res, err)
}

func (s *server) postToJob(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.PostInput
	number, err := jobNumber(r)
	if err == nil {
		err = boardBody(w, r, &in)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.b.PostToJob(r.Context(), a, number, in)
	s.answer(w, http.StatusCreated, res, err)
}

func (s *server) decide(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.DecisionInput
	number, err := jobNumber(r)
	if err == nil {
		err = boardBody(w, r, &in)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.b.Decide(r.Context(), a, number, in)
	s.answer(w, http.StatusCreated, res, err)
}

func (s *server) answer(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, status, v)
}

func jobNumber(r *http.Request) (int64, error) {
	n, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.Join(bus.ErrInvalid, errors.New("a job is named by its number"))
	}
	return n, nil
}

func boardBody(w http.ResponseWriter, r *http.Request, in any) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBoardBody)).Decode(in); err != nil {
		return errors.Join(bus.ErrInvalid, err)
	}
	return nil
}
