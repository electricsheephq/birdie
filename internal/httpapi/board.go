package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"birdie/internal/bus"
	"birdie/internal/show"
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
	f := bus.BoardFilter{Repo: q.Get("repo"), Issue: q.Get("issue"), Owner: q.Get("owner"), State: q.Get("state"), All: q.Get("all") == "1"}
	list, err := s.b.Board(r.Context(), a, f)
	s.answer(w, r, http.StatusOK, list, err, func(b show.Board, w io.Writer) { b.List(w, list, f) })
}

func (s *server) searchBoard(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	found, err := s.b.SearchBoard(r.Context(), a, r.URL.Query().Get("q"))
	s.answer(w, r, http.StatusOK, found, err, func(b show.Board, w io.Writer) { b.Search(w, found) })
}

func (s *server) jobCard(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	number, err := jobNumber(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	card, err := s.b.Card(r.Context(), a, number, r.URL.Query().Get("all") == "1")
	s.answer(w, r, http.StatusOK, card, err, func(b show.Board, w io.Writer) { b.Card(w, card) })
}

func (s *server) roles(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	roles, err := s.b.Roles(r.Context(), a)
	s.answer(w, r, http.StatusOK, map[string]any{"roles": roles}, err, nil)
}

func (s *server) openJob(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.CardInput
	if err := boardBody(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.b.OpenJob(r.Context(), a, in)
	s.answer(w, r, http.StatusCreated, res, err, func(b show.Board, w io.Writer) { b.Opened(w, res, "") })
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
	s.answer(w, r, http.StatusOK, res, err, func(b show.Board, w io.Writer) { b.Changed(w, res, "") })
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
	s.answer(w, r, http.StatusCreated, res, err, func(b show.Board, w io.Writer) { b.Posted(w, in, res, "") })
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
	s.answer(w, r, http.StatusCreated, res, err, func(b show.Board, w io.Writer) { b.Decided(w, res, "") })
}

// answer sends v, or with view=text what a tool shows its model, as
// {"text": ...}. A write adds the job's "number", for the next call, and the
// "threads" it sent a message on.
func (s *server) answer(w http.ResponseWriter, r *http.Request, status int, v any, err error, text func(show.Board, io.Writer)) {
	if err != nil {
		s.fail(w, err)
		return
	}
	if text != nil && r.URL.Query().Get("view") == "text" {
		agents, err := s.b.Agents(r.Context())
		if err != nil {
			s.log.Warn("board: sessions are shown by their ids", "err", err)
		}
		var out strings.Builder
		text(show.Board{Sessions: show.SessionNames(agents), Now: time.Now(), Tools: true}, &out)
		shown := map[string]any{"text": strings.TrimSpace(out.String())}
		if res, ok := v.(bus.BoardResult); ok {
			shown["number"] = res.Job.Number
			if threads := res.Threads(); len(threads) > 0 {
				shown["threads"] = threads
			}
		}
		v = shown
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
