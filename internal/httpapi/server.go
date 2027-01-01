// Package httpapi exposes the bus over a small authenticated JSON API. It is
// the universal entry point: the MCP bridge, the CLI and any remote agent
// with a token all talk to the bus through it.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"birdie/internal/bus"
)

const maxBody = bus.MaxRequestBytes

type server struct {
	b   *bus.Bus
	log *slog.Logger
}

func New(b *bus.Bus, log *slog.Logger) http.Handler {
	s := &server{b: b, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /v1/me", s.auth(s.me))
	mux.HandleFunc("GET /v1/agents", s.auth(s.agents))
	mux.HandleFunc("POST /v1/messages", s.auth(s.send))
	mux.HandleFunc("GET /v1/inbox", s.auth(s.inbox))
	mux.HandleFunc("GET /v1/unread", s.auth(s.unread))
	mux.HandleFunc("POST /v1/messages/{id}/ack", s.auth(s.ack))
	mux.HandleFunc("POST /v1/messages/{id}/nack", s.auth(s.nack))
	mux.HandleFunc("POST /v1/messages/{id}/renew", s.auth(s.renew))
	mux.HandleFunc("POST /v1/messages/{id}/acknowledge", s.auth(s.acknowledge))
	mux.HandleFunc("POST /v1/messages/{id}/later", s.auth(s.later))
	mux.HandleFunc("PUT /v1/sessions/{id}", s.auth(s.reportSession))
	mux.HandleFunc("PUT /v1/sessions/{id}/hold", s.auth(s.setHold))
	mux.HandleFunc("PUT /v1/sessions/{id}/introduction", s.auth(s.introduce))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.auth(s.endSession))
	mux.HandleFunc("GET /v1/threads/{id}", s.auth(s.thread))
	mux.HandleFunc("GET /v1/sent", s.auth(s.sent))
	s.boardRoutes(mux)
	return mux
}

type handler func(http.ResponseWriter, *http.Request, bus.Agent)

func (s *server) auth(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		a, err := s.b.Authenticate(r.Context(), strings.TrimSpace(token))
		if err != nil {
			s.fail(w, err)
			return
		}
		h(w, r, a)
	}
}

func (s *server) me(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	writeJSON(w, http.StatusOK, a)
}

func (s *server) agents(w http.ResponseWriter, r *http.Request, _ bus.Agent) {
	list := s.b.Agents
	if r.URL.Query().Get("closed") == "1" {
		list = s.b.AgentsWithClosedSessions
	}
	agents, err := list(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (s *server) send(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.SendInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		s.fail(w, errors.Join(bus.ErrInvalid, err))
		return
	}
	bus.ClearDecisionFormMeta(in.Meta)
	delete(in.Meta, bus.BoardRingKey)
	m, err := s.b.Send(r.Context(), a.Name, in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, publicMessage(m))
}

func (s *server) inbox(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		secs, err := strconv.ParseFloat(v, 64)
		if err != nil || secs < 0 {
			s.fail(w, errors.Join(bus.ErrInvalid, errors.New("wait must be a non-negative number of seconds")))
			return
		}
		wait = time.Duration(secs * float64(time.Second))
	}
	in := bus.ReceiveInput{Agent: a.Name, Thread: r.URL.Query().Get("thread_id"), Session: r.URL.Query().Get("session"), Wait: wait,
		Push: r.URL.Query().Get("push") == "1", At: r.URL.Query().Get("at")}
	in.DeadlineShown = r.URL.Query().Get("deadlines") == "1"
	in.Triage = in.At != "" && r.URL.Query().Get("triage") == "1"
	if in.At == bus.Turn {
		if in.Triage {
			if ms, err := strconv.ParseInt(r.URL.Query().Get("owner_at"), 10, 64); err == nil && ms > 0 {
				in.OwnerAt = time.UnixMilli(ms)
			}
			in.OwnerBusy = r.URL.Query().Get("owner_busy") == "1"
		}
		if v := r.URL.Query().Get("digest"); strings.TrimLeft(v, "0123456789") == "" {
			// ParseUint saturates at 16 bits on overflow. Cap seconds before converting to a duration.
			seconds, _ := strconv.ParseUint(v, 10, 16)
			if limit := uint64(bus.MaxDigest / time.Second); seconds > limit {
				seconds = limit
			}
			in.Digest = time.Duration(int64(seconds)) * time.Second
		}
	}
	if v := r.URL.Query().Get("lease"); v != "" {
		secs, err := strconv.ParseFloat(v, 64)
		if err != nil || secs < 0 {
			s.fail(w, errors.Join(bus.ErrInvalid, errors.New("lease must be a non-negative number of seconds")))
			return
		}
		in.Lease = time.Duration(secs * float64(time.Second))
	}
	msgs, err := s.b.ReceiveFor(r.Context(), in)
	if err != nil {
		s.fail(w, err)
		return
	}
	if r.URL.Query().Get("later") == "1" && len(msgs) > 0 {
		s.b.OfferLater(r.Context(), a.Name, in.Session, msgs)
	}
	err = r.Context().Err()
	if err == nil {
		err = writeJSON(w, http.StatusOK, map[string]any{"messages": publicMessages(msgs)})
	}
	if err != nil && in.Lease > 0 && len(msgs) > 0 {
		// The caller couldn't read the claim. Return it even if the request
		// was cancelled, including any reservation it made for a digest.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		for _, m := range msgs {
			if err := s.b.Nack(ctx, a.Name, m.ID, m.LeaseUntil); err != nil {
				s.log.Error("return unwritten inbox claim", "id", m.ID, "err", err)
				break
			}
		}
	}
}

func (s *server) unread(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	query := r.URL.Query()
	counts, err := s.b.UnreadCounts(r.Context(), bus.ReceiveInput{Agent: a.Name, Session: query.Get("session")})
	if err != nil {
		s.fail(w, err)
		return
	}
	reply := map[string]int64{"unread": int64(counts.Unread)}
	if query.Get("urgent") == "1" {
		reply["urgent"] = int64(counts.Urgent)
		if counts.NewestP0 > 0 {
			reply["newest_p0"] = counts.NewestP0
		}
	}
	writeJSON(w, http.StatusOK, reply)
}

func (s *server) ack(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	if reason := r.URL.Query().Get("unanswered"); reason != "" {
		s.settle(w, r, a, func(ctx context.Context, agent, id string, lease ...int64) error {
			return s.b.AckUnanswered(ctx, agent, id, reason, lease...)
		})
		return
	}
	s.settle(w, r, a, s.b.Ack)
}

func (s *server) nack(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	s.settle(w, r, a, s.b.Nack)
}

func (s *server) renew(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	query := r.URL.Query()
	current, err := strconv.ParseInt(query.Get("lease_until"), 10, 64)
	if err != nil || current <= 0 {
		s.fail(w, errors.Join(bus.ErrInvalid, errors.New("lease_until must be a positive timestamp")))
		return
	}
	var seconds uint64
	if v := query.Get("lease"); v != "" {
		seconds, err = strconv.ParseUint(v, 10, 64)
		if err != nil || seconds == 0 {
			s.fail(w, errors.Join(bus.ErrInvalid, errors.New("lease must be a positive whole number of seconds")))
			return
		}
	}
	until, err := s.b.Renew(r.Context(), a.Name, r.PathValue("id"), current, seconds)
	if err != nil {
		s.fail(w, err)
		return
	}
	if until == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{
			"code": "claim_changed", "error": "The claim changed or expired. Use the current claim to renew it.",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"lease_until": until})
}

func (s *server) settle(w http.ResponseWriter, r *http.Request, a bus.Agent, call func(context.Context, string, string, ...int64) error) {
	var lease int64
	if v := r.URL.Query().Get("lease_until"); v != "" {
		var err error
		lease, err = strconv.ParseInt(v, 10, 64)
		if err != nil || lease <= 0 {
			s.fail(w, errors.Join(bus.ErrInvalid, errors.New("lease_until must be a positive timestamp")))
			return
		}
	}
	if err := call(r.Context(), a.Name, r.PathValue("id"), lease); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) acknowledge(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in struct {
		Note string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		s.fail(w, errors.Join(bus.ErrInvalid, err))
		return
	}
	if err := s.b.Acknowledge(r.Context(), a.Name, r.URL.Query().Get("session"), r.PathValue("id"), in.Note); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) later(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.LaterInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		s.fail(w, errors.Join(bus.ErrInvalid, err))
		return
	}
	text, err := s.b.Later(r.Context(), a.Name, r.URL.Query().Get("session"), r.PathValue("id"), in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

func (s *server) reportSession(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.SessionInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		s.fail(w, errors.Join(bus.ErrInvalid, err))
		return
	}
	if err := s.b.ReportSession(r.Context(), a.Name, r.PathValue("id"), in); err != nil {
		s.fail(w, err)
		return
	}
	// The session learns the delivery settings that survive its reports.
	session, err := s.b.Session(r.Context(), a.Name, r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := map[string]any{"pull_only": session.PullOnly, "hold_until": session.HoldUntil}
	if ok, err := s.b.MayLater(r.Context(), a.Name, session.ID); err == nil && ok {
		out["later"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) setHold(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in struct {
		Until *time.Time `json:"until"`
		Clear *bool      `json:"clear"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		s.fail(w, errors.Join(bus.ErrInvalid, err))
		return
	}
	var until time.Time
	switch {
	case in.Clear == nil && in.Until != nil && !in.Until.IsZero():
		until = *in.Until
	case in.Clear != nil && *in.Clear && in.Until == nil:
	default:
		s.fail(w, errors.Join(bus.ErrInvalid, errors.New("give an RFC3339 until time or clear: true")))
		return
	}
	session, err := s.b.SetHold(r.Context(), a.Name, r.PathValue("id"), until)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *server) introduce(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	var in bus.Introduction
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		s.fail(w, errors.Join(bus.ErrInvalid, err))
		return
	}
	session, err := s.b.Introduce(r.Context(), a.Name, r.PathValue("id"), in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *server) endSession(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	if err := s.b.EndSession(r.Context(), a.Name, r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) thread(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	msgs, err := s.b.ThreadWithReceipts(r.Context(), r.PathValue("id"), a.Name)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := map[string]any{"messages": publicMessages(msgs)}
	if status := bus.ThreadStatus(msgs); status != "" {
		out["status"] = status
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) sent(w http.ResponseWriter, r *http.Request, a bus.Agent) {
	q := r.URL.Query()
	hours, _ := strconv.ParseFloat(q.Get("since_hours"), 64)
	if !(hours > 0) {
		hours = 24
	}
	since := time.Now().Add(-time.Duration(min(hours, 168) * float64(time.Hour)))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	msgs, err := s.b.Sent(r.Context(), a.Name, q.Get("session"), since, q.Get("open") == "1", min(limit, 50))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": publicMessages(msgs)})
}

// Shadow routing records belong to the local report. Bridges may display all the metadata we return.
func publicMessage(m bus.Message) bus.Message {
	m.Meta = maps.Clone(m.Meta)
	delete(m.Meta, "route")
	delete(m.Meta, "kind_source")
	delete(m.Meta, "kind_warning")
	delete(m.Meta, bus.BoardRingKey)
	return m
}

func publicMessages(msgs []bus.Message) []bus.Message {
	out := slices.Clone(msgs)
	for i := range out {
		out[i] = publicMessage(out[i])
	}
	return out
}

func (s *server) fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, bus.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, bus.ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, bus.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, bus.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, bus.ErrLoop):
		status = http.StatusTooManyRequests
	case errors.Is(err, context.Canceled):
		return // client went away
	}
	msg := err.Error()
	if status == http.StatusInternalServerError {
		s.log.Error("request failed", "err", err)
		msg = "internal error"
	}
	body := map[string]any{"error": msg}
	if e, ok := bus.AsAddressError(err); ok {
		// A recipient that names no running session: say why, and which
		// sessions are running, so the sender can address one.
		body["code"], body["sessions"] = e.Code, e.Live
	} else if bus.IsDecisionFormError(err) {
		body["code"] = "decision_form"
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}
