package store_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"birdie/internal/store"
)

// Each runs all the time, also on a machine where no letter ever slept.
func TestTheQueriesForSleepsGoByIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, tc := range []struct {
		name, query string
		args        []any
		want        []string
	}{
		{"a reply", store.RemindersQuery, []any{"x", 1}, []string{"SEARCH z USING INDEX sqlite_autoindex_sleeps_1 (message_id=?)", "SEARCH m USING INDEX sqlite_autoindex_messages_1 (id=?)"}},
		{"a report", store.HoldsQuery, []any{"x", "y", "z"}, []string{"SEARCH board_roles USING INDEX sqlite_autoindex_board_roles_1 (name=?)"}},
		{"the minute sweep", store.IdleQuery, []any{1, 1}, []string{"SEARCH m USING INDEX messages_", "(recipient=?", "SEARCH z USING INDEX sqlite_autoindex_sleeps_1 (message_id=?)", "messages_sent (sender=? AND from_session=? AND seq>?)"}},
		{"a reminder that is read", store.NotForMe, []any{"x", "y"}, []string{"messages_sent (sender=? AND from_session=? AND seq>?)", "SEARCH n USING INDEX sqlite_autoindex_messages_1 (id=?)"}},
		{"the clean-up", store.ForgetSleeps, []any{1, "x"}, []string{"SEARCH sleeps USING INDEX sleeps_due (woke_at>? AND woke_at<?)", "SEARCH messages USING INDEX sqlite_autoindex_messages_1 (id=?)"}},
	} {
		rows, err := raw.Query(`EXPLAIN QUERY PLAN `+tc.query, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, x int
			var step string
			if err := rows.Scan(&id, &parent, &x, &step); err != nil {
				t.Fatal(err)
			}
			plan += "  " + step + "\n"
		}
		rows.Close()
		for _, want := range tc.want {
			if !strings.Contains(plan, want) {
				t.Errorf("%s: no %q", tc.name, want)
			}
		}
		for _, table := range []string{"SCAN m", "SCAN z", "SCAN s", "SCAN r", "SCAN n", "SCAN board_roles"} { // the agents are few
			if strings.Contains(plan, table) {
				t.Errorf("%s: %s", tc.name, table)
			}
		}
		t.Logf("%s\n%s", tc.name, plan)
	}
}
