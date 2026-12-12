package httpapi_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func TestSentAndThreadCarryReceiptsOverHTTP(t *testing.T) {
	api, b := priorityAPI(t)
	ctx := t.Context()
	preview := strings.Repeat("界", bus.PreviewRunes)
	body := preview + " over the limit\r\nsecond line"
	m, err := b.Send(ctx, "alice", bus.SendInput{
		To: "bob/desk", FromSession: "desk", Content: body, Priority: "p1", Kind: "status", State: "running",
		Meta: map[string]string{"wanted": "detail"},
	})
	if err != nil {
		t.Fatal(err)
	}
	short := "first line"
	open, err := b.Send(ctx, "alice", bus.SendInput{To: "bob/desk", FromSession: "desk", Content: short + "\r\nsecond line"})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := b.ReceiveFor(ctx, bus.ReceiveInput{Agent: "bob", Session: "desk", Thread: m.ThreadID, Lease: time.Minute})
	if err != nil || len(claimed) != 1 || claimed[0].ID != m.ID {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := b.Ack(ctx, "bob", m.ID, claimed[0].LeaseUntil); err != nil {
		t.Fatal(err)
	}
	read := func(path string) []bus.Message {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer alice-tok")
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, res.Code)
		}
		var raw struct{ Messages []map[string]json.RawMessage }
		if err := json.Unmarshal(res.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		for _, row := range raw.Messages {
			for key := range row {
				if strings.EqualFold(key, "trace") {
					t.Fatal("internal trace is present in public JSON")
				}
			}
		}
		var out struct{ Messages []bus.Message }
		if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Messages
	}
	thread := read("/v1/threads/" + m.ThreadID)
	if len(thread) != 1 || thread[0].Content != body || thread[0].Receipt == nil {
		t.Fatalf("thread returned %d rows, want full content and a receipt", len(thread))
	}
	if r := thread[0].Receipt; r.State != bus.StatusDelivered || r.DeliveredAt.IsZero() || r.Session != "bob · desk" || r.How != "turn" {
		t.Fatalf("thread receipt = %+v", r)
	}
	sent := read("/v1/sent?session=desk&since_hours=24&limit=2")
	if len(sent) != 2 || sent[0].ID != open.ID || sent[0].Content != short || sent[1].ID != m.ID || sent[1].Content != preview {
		t.Fatalf("sent returned %d rows, want both messages newest first with their previews", len(sent))
	}
	if sent[1].Receipt == nil || *sent[1].Receipt != *thread[0].Receipt || !maps.Equal(sent[1].Meta, map[string]string{"kind": "status", "state": "running"}) {
		t.Fatalf("sent receipt = %+v, meta = %v", sent[1].Receipt, sent[1].Meta)
	}
	if sent := read("/v1/sent?session=desk&open=1"); len(sent) != 1 || sent[0].ID != open.ID || sent[0].Receipt == nil {
		t.Fatalf("open sent = %+v, want only the queued message and its receipt", sent)
	}
	if sent := read("/v1/sent"); sent == nil || len(sent) != 0 {
		t.Fatalf("sessionless sent = %+v, want an empty array", sent)
	}
}

func TestOnlyDeadlinesEqualToOneMarkAnInboxClaim(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		want        bool
	}{
		{name: "one", query: "&deadlines=1", want: true},
		{name: "absent"},
		{name: "zero", query: "&deadlines=0"},
		{name: "true", query: "&deadlines=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, b := priorityAPI(t)
			ctx := t.Context()
			m, err := b.Send(ctx, "alice", bus.SendInput{To: "bob/desk", Content: "update",
				ProceedAt: time.Now().Add(time.Hour).Format(time.RFC3339)})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/v1/inbox?session=desk&lease=60"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer bob-tok")
			res := httptest.NewRecorder()
			api.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("inbox = %d, want 200", res.Code)
			}
			rows, err := b.Thread(ctx, m.ThreadID, "alice")
			if err != nil || len(rows) != 1 || rows[0].Status != bus.StatusClaimed || rows[0].Trace == nil {
				t.Fatalf("thread = %+v, %v, want a claimed message with a trace", rows, err)
			}
			if got := rows[0].Trace.DeadlineShown; got != tc.want {
				t.Fatalf("deadline shown = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSentClampsItsBounds(t *testing.T) {
	api, b := priorityAPI(t)
	b.LoopLimit = -1
	now := time.Now()
	sentAt := now
	b.Now = func() time.Time { return sentAt }
	send := func(session string, age time.Duration) {
		t.Helper()
		sentAt = now.Add(-age)
		if _, err := b.Send(t.Context(), "alice", bus.SendInput{To: "bob", FromSession: session, Content: "update"}); err != nil {
			t.Fatal(err)
		}
	}
	send("hours", 169*time.Hour)
	send("hours", 25*time.Hour)
	send("hours", time.Hour)
	for range 51 {
		send("limit", 0)
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"session=hours&since_hours=0", 1},
		{"session=hours&since_hours=-1", 1},
		{"session=hours&since_hours=NaN", 1},
		{"session=hours&since_hours=1000", 2},
		{"session=hours&since_hours=words", 1},
		{"session=limit&limit=0", 20},
		{"session=limit&limit=-5", 20},
		{"session=limit&limit=500", 50},
		{"session=limit&limit=words", 20},
	} {
		t.Run(tc.query, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/sent?"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer alice-tok")
			res := httptest.NewRecorder()
			api.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("GET /v1/sent = %d, want 200", res.Code)
			}
			var out struct{ Messages []bus.Message }
			if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if len(out.Messages) != tc.want {
				t.Fatalf("sent rows = %d, want %d", len(out.Messages), tc.want)
			}
		})
	}
}
