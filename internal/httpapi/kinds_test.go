package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestSendDecodesKindStateAndAwareness(t *testing.T) {
	api, _ := priorityAPI(t)
	send := func(fields string) bus.Message {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
			`{"to":"bob/desk","content":"update","kind_aware":true`+fields+`}`))
		req.Header.Set("Authorization", "Bearer alice-tok")
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		if res.Code != http.StatusCreated {
			t.Errorf("send %q: %d, want 201: %s", fields, res.Code, res.Body)
		}
		var m bus.Message
		if err := json.Unmarshal(res.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, fields := range []string{`,"kind":"unknown"`, `,"kind":"status","state":"frozen"`, `,"kind":"fyi","state":"done"`} {
		if m := send(fields); !strings.Contains(m.Note, "kind: invalid;") {
			t.Errorf("invalid send %q: %+v", fields, m)
		}
	}
	m := send(`,"kind":"Status","state":"failing"`)
	if m.Meta["kind"] != "status" || m.Meta["state"] != "failing" {
		t.Fatalf("status metadata: %v", m.Meta)
	}
	m = send("")
	if !strings.Contains(m.Note, "kind: missing;") {
		t.Fatalf("aware send without kind: %+v", m)
	}
}

func TestMessageResponsesHideShadowMetadata(t *testing.T) {
	api, b := priorityAPI(t)
	request := func(method, path, agent, body string, want int, out any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+agent+"-tok")
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		if err := json.Unmarshal(res.Body.Bytes(), out); res.Code != want || err != nil {
			t.Fatalf("%s %s: %d, %v: %s", method, path, res.Code, err, res.Body)
		}
	}
	check := func(source string, m bus.Message) {
		t.Helper()
		for _, key := range []string{"route", "kind_source", "kind_warning"} {
			if _, ok := m.Meta[key]; ok {
				t.Errorf("%s exposed %q in %v", source, key, m.Meta)
			}
		}
		if m.Meta["kind"] != "result" || m.Meta["context"] != "example" {
			t.Errorf("%s dropped public metadata: %v", source, m.Meta)
		}
	}
	var sent bus.Message
	request("POST", "/v1/messages", "alice", `{"to":"bob/desk","content":"update","kind":"result","meta":{"context":"example"}}`, 201, &sent)
	check("send", sent)
	for _, path := range []string{"/v1/threads/" + sent.ThreadID, "/v1/inbox?session=desk&lease=60"} {
		var out struct{ Messages []bus.Message }
		request("GET", path, "bob", "", 200, &out)
		if len(out.Messages) != 1 || out.Messages[0].ID != sent.ID {
			t.Fatalf("%s returned %+v", path, out.Messages)
		}
		check(path, out.Messages[0])
	}
	stored, err := b.Thread(context.Background(), sent.ThreadID, "alice")
	if err != nil || len(stored) != 1 ||
		stored[0].Meta["route"] != "turn" || stored[0].Meta["kind_source"] != "sender" ||
		stored[0].Meta["kind_warning"] != "result_not_answer" {
		t.Fatalf("internal metadata was lost: %+v, %v", stored, err)
	}
}
