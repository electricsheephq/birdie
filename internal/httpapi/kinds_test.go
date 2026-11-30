package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestSendDecodesKindStateAndAwareness(t *testing.T) {
	api, _ := priorityAPI(t)
	send := func(fields string, want int) bus.Message {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
			`{"to":"bob/desk","content":"update","kind_aware":true`+fields+`}`))
		req.Header.Set("Authorization", "Bearer alice-tok")
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("send %q: %d, want %d: %s", fields, res.Code, want, res.Body)
		}
		var m bus.Message
		if err := json.Unmarshal(res.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	send(`,"kind":"unknown"`, http.StatusBadRequest)
	send(`,"kind":"status","state":"frozen"`, http.StatusBadRequest)
	send(`,"kind":"fyi","state":"done"`, http.StatusBadRequest)
	m := send(`,"kind":"status","state":"failing"`, http.StatusCreated)
	if m.Meta["kind"] != "status" || m.Meta["state"] != "failing" || m.Meta["route"] != "digest" {
		t.Fatalf("status metadata: %v", m.Meta)
	}
	m = send("", http.StatusCreated)
	if m.Meta["kind_warning"] != "missing" || !strings.Contains(m.Note, "kind: missing") {
		t.Fatalf("aware send without kind: %+v", m)
	}
}
