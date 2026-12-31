package httpapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"birdie"
)

func TestTheGuideIsReadOneSectionAtATime(t *testing.T) {
	api, _ := priorityAPI(t)
	get := func(path, token string) (int, string, string) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", token)
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		var out struct{ Text, Error string }
		if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v: %s", path, err, res.Body)
		}
		return res.Code, out.Text, out.Error
	}
	names := []string{"start", "messages", "board", "decisions", "safety", "connect"}
	var sections []string
	for _, name := range names {
		code, text, _ := get("/v1/guide?section="+name, "Bearer alice-tok")
		if code != 200 || !strings.HasPrefix(text, "# "+name+"\n") {
			t.Errorf("%s: %d %q", name, code, text)
		}
		sections = append(sections, text)
	}
	if whole := strings.Join(sections, "\n\n") + "\n"; whole != birdie.Guide {
		t.Errorf("the sections together aren't the guide:\n%s", whole)
	}
	for _, path := range []string{"/v1/guide", "/v1/guide?section=", "/v1/guide?section=+Start+"} {
		if code, text, _ := get(path, "Bearer alice-tok"); code != 200 || text != sections[0] {
			t.Errorf("%s: %d %q", path, code, text)
		}
	}
	if code, _, err := get("/v1/guide?section=frob", "Bearer alice-tok"); code != 404 || !strings.HasSuffix(err, `no section "frob"; it has `+strings.Join(names, ", ")) {
		t.Errorf("an unknown section: %d %q", code, err)
	}
	for _, token := range []string{"", "Bearer ", "Bearer wrong"} {
		if code, text, _ := get("/v1/guide", token); code != 401 || text != "" {
			t.Errorf("with %q: %d %q", token, code, text)
		}
	}
}
