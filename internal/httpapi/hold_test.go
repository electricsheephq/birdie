package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHoldEndpointScopesWritesAndReportsTheStoredEnd(t *testing.T) {
	d := newDigestInbox(t)
	end := d.now.Add(12 * time.Hour)
	body := func(until time.Time) string {
		return fmt.Sprintf(`{"until":%q}`, until.Format(time.RFC3339Nano))
	}
	put := func(agent, path, input string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/v1/sessions/"+path, strings.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+agent+"-tok")
		resp := httptest.NewRecorder()
		d.api.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("%s %s %s: %d, want %d: %s", agent, path, input, resp.Code, want, resp.Body)
		}
		return resp
	}
	checkEnd := func(resp *httptest.ResponseRecorder, want time.Time) {
		t.Helper()
		var result struct {
			PullOnly  bool      `json:"pull_only"`
			HoldUntil time.Time `json:"hold_until"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || !result.HoldUntil.Equal(want) || result.PullOnly {
			t.Fatalf("hold response = %+v, %v; want %v", result, err, want)
		}
	}
	put("alice", "desk/hold", body(end), http.StatusNotFound)
	put("bob", "unknown/hold", body(end), http.StatusNotFound)
	for _, bad := range []string{
		`{}`, `{"until":"15:30"}`, `{"clear":false}`,
		`{"clear":true,"until":"2000-01-01T00:00:00Z"}`, body(*d.now), body(end.Add(time.Minute)),
	} {
		resp := put("bob", "desk/hold", bad, http.StatusBadRequest)
		if bad == body(end.Add(time.Minute)) && !strings.Contains(resp.Body.String(), "12 hours") {
			t.Fatalf("over limit: %s", resp.Body)
		}
	}
	checkEnd(put("bob", "desk/hold", body(end), http.StatusOK), end)
	checkEnd(put("bob", "desk", `{"name":"work"}`, http.StatusOK), end)
	checkEnd(put("bob", "desk/hold", `{"clear":true}`, http.StatusOK), *d.now)
	d.claim(t, "bob", "desk", "at=turn")
	checkEnd(put("bob", "desk", `{"name":"work"}`, http.StatusOK), time.Time{})
}
