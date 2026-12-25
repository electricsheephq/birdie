package httpapi

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"

	"birdie"
	"birdie/internal/bus"
)

// guide answers with one section of the guide, as {"text": ...}.
func (s *server) guide(w http.ResponseWriter, r *http.Request, _ bus.Agent) {
	want := cmp.Or(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("section"))), "start")
	var names []string
	for section := range strings.SplitSeq("\n"+birdie.Guide, "\n# ") {
		name, _, _ := strings.Cut(section, "\n")
		if name == want {
			writeJSON(w, http.StatusOK, map[string]string{"text": "# " + strings.TrimSpace(section)})
			return
		}
		if name != "" {
			names = append(names, name)
		}
	}
	s.fail(w, fmt.Errorf("%w: the guide has no section %q; it has %s", bus.ErrNotFound, want, strings.Join(names, ", ")))
}
