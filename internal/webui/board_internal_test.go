package webui

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestARefusalByTheBoardsAccessRuleIsForbidden(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &server{Options: Options{Bus: bus.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))}}
	owner := reader
	defer func() { reader = owner }()
	reader = bus.Agent{Name: Me, Delivery: "webhook"}
	card := httptest.NewRequest(http.MethodGet, "/ui/api/board/1", nil)
	card.SetPathValue("number", "1")
	for _, c := range []struct {
		handler http.HandlerFunc
		req     *http.Request
	}{
		{s.board, httptest.NewRequest(http.MethodGet, "/ui/api/board", nil)},
		{s.jobCard, card},
		{s.searchBoard, httptest.NewRequest(http.MethodGet, "/ui/api/board/search?q=x", nil)},
	} {
		res := httptest.NewRecorder()
		c.handler(res, c.req)
		if res.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403: %s", c.req.URL, res.Code, res.Body)
		}
	}
}
