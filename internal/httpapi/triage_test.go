package httpapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/httpapi"
	"birdie/internal/mcpserver"
	"birdie/internal/store"
)

type digestMessage struct {
	bus.Message
	Trail  string `json:"trail"`
	Folded int    `json:"folded"`
	More   int    `json:"more"`
	Digest bool   `json:"digest"`
}

type triageInbox struct {
	t   *testing.T
	b   *bus.Bus
	st  *store.SQLite
	raw *sql.DB
	api http.Handler
	now time.Time
}

func newTriageInbox(t *testing.T) *triageInbox {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	b := bus.New(st, nil)
	f := &triageInbox{t: t, b: b, st: st, raw: raw, api: httpapi.New(b, nil), now: time.Unix(1_800_000_000, 0).UTC()}
	b.Now = func() time.Time { return f.now }
	for _, name := range []string{"alice", "bob", "carol"} {
		if err := st.CreateAgent(ctx, bus.Agent{Name: name, TokenHash: bus.HashToken(name + "-test"), Delivery: bus.DeliveryPull, CreatedAt: f.now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.ReportSession(ctx, "bob", "desk", bus.SessionInput{Name: "work", Tier: bus.TierPush}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *triageInbox) setting(key, value string) {
	f.t.Helper()
	if err := f.st.SetAgentConfig(context.Background(), "bob", key, value); err != nil {
		f.t.Fatal(err)
	}
}

func (f *triageInbox) add(id, thread, sender, priority, kind, state, content string) {
	f.t.Helper()
	if content == "" {
		content = id
	}
	err := f.st.InsertMessage(context.Background(), bus.Message{
		ID: id, ThreadID: thread, From: sender, To: "bob", ToSession: "desk", Content: content,
		Priority: priority, Meta: map[string]string{"kind": kind, "state": state}, Status: bus.StatusQueued, CreatedAt: f.now,
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *triageInbox) request(method, path string, want int) string {
	f.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer bob-test")
	res := httptest.NewRecorder()
	f.api.ServeHTTP(res, req)
	if res.Code != want {
		f.t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
	}
	return res.Body.String()
}

func (f *triageInbox) claim(query string, want ...string) ([]digestMessage, string) {
	f.t.Helper()
	raw := f.request("GET", "/v1/inbox?push=1&session=desk&lease=5"+query, 200)
	var out struct{ Messages []digestMessage }
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Messages {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, want) {
		f.t.Fatalf("claim IDs = %v, want %v", ids, want)
	}
	return out.Messages, raw
}

type claimRow struct {
	status, takenBy           string
	lease, release, delivered int64
}

func (f *triageInbox) row(id string) claimRow {
	f.t.Helper()
	var r claimRow
	if err := f.raw.QueryRow(`SELECT status, taken_by, lease_until, release_id, COALESCE(delivered_at, 0)
		FROM messages WHERE id = ?`, id).Scan(&r.status, &r.takenBy, &r.lease, &r.release, &r.delivered); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *triageInbox) releases() [][4]int64 {
	f.t.Helper()
	rows, err := f.raw.Query(`SELECT r.id, r.digest, r.released_at, COALESCE(m.seq, 0)
		FROM inbox_releases r LEFT JOIN messages m ON m.release_id = r.id
		WHERE r.recipient = 'bob' AND r.session = 'desk' ORDER BY r.id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out [][4]int64
	for rows.Next() {
		var row [4]int64
		if err := rows.Scan(&row[0], &row[1], &row[2], &row[3]); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

const positionedTriage = "&at=boundary&triage=1"

func TestTriageOffAndOldClientsKeepTheIdenticalClaim(t *testing.T) {
	type observation struct {
		claim, note string
		text        []string
		rows        []claimRow
		releases    [][4]int64
	}
	run := func(setting, query string) observation {
		f := newTriageInbox(t)
		f.setting("triage", setting)
		f.claim("&at=boundary")
		note, err := f.b.Send(context.Background(), "alice", bus.SendInput{To: "bob/desk", Content: "update", Priority: "p3"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.raw.Exec("DELETE FROM messages WHERE id = ?", note.ID); err != nil {
			t.Fatal(err)
		}
		f.add("old", "t", "alice", "p3", "status", "running", "")
		f.add("new", "t", "alice", "p3", "status", "running", "")
		f.add("failure", "t", "alice", "p3", "status", "failing", "")
		f.add("ready", "t", "alice", "p1", "", "", "")
		f.now = f.now.Add(bus.Coalesce)
		msgs, raw := f.claim(query, "ready", "old", "new", "failure")
		out := observation{claim: raw, note: note.Note, releases: f.releases()}
		for _, m := range msgs {
			out.text = append(out.text, mcpserver.PushText(m.Message))
			out.rows = append(out.rows, f.row(m.ID))
		}
		return out
	}
	want := run("", "&at=boundary")
	for _, tc := range [][2]string{{"", positionedTriage}, {"off", positionedTriage}, {"on", "&at=boundary"}} {
		if got := run(tc[0], tc[1]); !reflect.DeepEqual(got, want) {
			t.Errorf("setting %q, query %q changed the baseline: got %+v, want %+v", tc[0], tc[1], got, want)
		}
	}
}

func TestTriageFoldsStatusBySenderAndKeepsFailuresAndMissingStates(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage:work", "on")
	for _, row := range [][3]string{
		{"a1", "alice", "running"}, {"c1", "carol", "running"}, {"a2", "alice", "running"},
		{"a3", "alice", "running"}, {"c2", "carol", "running"}, {"done", "alice", "done"},
		{"failure1", "carol", "failing"}, {"failure2", "carol", "failing"}, {"missing", "carol", ""},
	} {
		f.add(row[0], "t", row[1], "p3", "status", row[2], "")
	}
	f.now = f.now.Add(bus.DigestEvery)
	msgs, _ := f.claim(positionedTriage, "failure1", "failure2", "a3", "c2", "done", "missing")
	for i, m := range msgs {
		wantTrail := []string{"", "", "", "", "running x3 -> done", "running x2 -> failing x2"}[i]
		wantFold := []int{0, 0, 2, 1, 0, 0}[i]
		if !m.Digest || m.Trail != wantTrail || m.Folded != wantFold || m.More != 0 {
			t.Errorf("%s: trail=%q folded=%d more=%d digest=%t", m.ID, m.Trail, m.Folded, m.More, m.Digest)
		}
	}
	if releases := f.releases(); len(releases) != 9 {
		t.Fatalf("release rows = %v, want one for each of 9 statuses", releases)
	}
}

func TestTriageOnlyAppliesToPositionedClientsAndRespectsASessionOptOut(t *testing.T) {
	for _, tc := range []struct {
		name, setting, query string
		want                 []string
	}{
		{"no position", "on", "&triage=1", []string{"a", "b", "ready"}},
		{"session off", "off", positionedTriage, []string{"ready", "a", "b"}},
		{"session on", "on", positionedTriage, []string{"ready", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTriageInbox(t)
			f.setting("triage", "on")
			f.setting("triage:work", tc.setting)
			f.add("a", "t", "alice", "p3", "status", "ok", "")
			f.add("b", "t", "alice", "p3", "status", "ok", "")
			f.add("ready", "t", "alice", "p1", "", "", "")
			f.now = f.now.Add(bus.Coalesce)
			f.claim(tc.query, tc.want...)
		})
	}
}

func TestTriageFlushesBesideTheNewestReadyRowAndCapsOnlyBlandUpdates(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("first-ready", "t", "alice", "p1", "", "", "")
	f.add("digest-other", "other", "alice", "p3", "fyi", "", "")
	f.add("result", "t", "alice", "p3", "result", "", "")
	f.add("failure", "t", "alice", "p3", "status", "failing", "")
	f.add("old-running", "t", "alice", "p3", "status", "running", "")
	f.add("new-running", "t", "alice", "p3", "status", "running", "")
	want := []string{"first-ready", "ready", "result", "failure"}
	for i := range 13 {
		id := fmt.Sprintf("fyi-%02d", i)
		f.add(id, "t", "alice", "p3", "fyi", "", "")
		if i >= 3 {
			want = append(want, id)
		}
	}
	f.add("ready", "t", "alice", "", "", "", "")
	f.add("digest-blocked", "other", "alice", "p3", "status", "blocked", "")
	f.add("digest-failing", "else", "alice", "p3", "status", "failing", "")
	f.now = f.now.Add(bus.Coalesce)
	msgs, _ := f.claim(positionedTriage, append(want, "digest-blocked", "digest-failing", "digest-other")...)
	if msgs[1].More != 4 || msgs[1].Digest {
		t.Fatalf("ready row = %+v, want more=4 including the capped status lead", msgs[1])
	}
	f.request("POST", "/v1/messages/ready/ack", 204)
	for _, id := range []string{"fyi-00", "fyi-01", "fyi-02", "old-running", "new-running"} {
		if row := f.row(id); row.status != bus.StatusDelivered {
			t.Errorf("%s did not follow ready settlement: %+v", id, row)
		}
	}
}

func TestTriageFlushesTheNewestTenFYIsAlongsideReadyMail(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("ready", "t", "alice", "p1", "", "", "")
	want := []string{"ready"}
	for i := range 13 {
		id := fmt.Sprintf("fyi-%d", i)
		f.add(id, "t", "alice", "p3", "fyi", "", "")
		if i >= 3 {
			want = append(want, id)
		}
	}
	f.now = f.now.Add(bus.Coalesce)
	msgs, _ := f.claim(positionedTriage, want...)
	if msgs[0].More != 3 {
		t.Errorf("ready more = %d, want 3", msgs[0].More)
	}
}

func TestTriageSelectsCriticalStatusesBeforeRowAndByteLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		body  string
	}{
		{"50 rows", 50, "progress"},
		{"64 KiB", 2, strings.Repeat("x", bus.MaxDigestBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTriageInbox(t)
			f.setting("triage", "on")
			for i := range tc.count {
				f.add(fmt.Sprintf("fyi-%d", i), "t", "alice", "p3", "fyi", "", tc.body)
			}
			f.add("critical", "t", "alice", "p3", "status", "failing", "")
			f.now = f.now.Add(bus.DigestEvery)
			want := []string{"critical"}
			if tc.count == 50 {
				for i := range 49 {
					want = append(want, fmt.Sprintf("fyi-%d", i))
				}
			}
			f.claim(positionedTriage, want...)
		})
	}
}

func TestTriageAckNackAndReplySettleTheWholeFold(t *testing.T) {
	for _, action := range []string{"ack", "nack", "reply"} {
		t.Run(action, func(t *testing.T) {
			f := newTriageInbox(t)
			f.setting("triage", "on")
			for _, id := range []string{"old", "lead"} {
				f.add(id, "t", "alice", "p3", "status", "running", "")
			}
			f.now = f.now.Add(bus.DigestEvery)
			msgs, _ := f.claim(positionedTriage, "lead")
			old, lead := f.row("old"), f.row("lead")
			if old.status != bus.StatusClaimed || old.takenBy != lead.takenBy || old.lease != lead.lease ||
				old.delivered != lead.delivered || old.release == 0 || old.release == lead.release || len(f.releases()) != 2 {
				t.Fatalf("folded=%+v lead=%+v releases=%v", old, lead, f.releases())
			}
			events, stop := f.b.Watch()
			defer stop()
			if action == "reply" {
				_, err := f.b.Send(context.Background(), "bob", bus.SendInput{FromSession: "desk", InReplyTo: "lead", Content: "received"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				f.request("POST", fmt.Sprintf("/v1/messages/lead/%s?lease_until=%d", action, msgs[0].LeaseUntil), 204)
			}
			want, wantLead, releases := bus.StatusDelivered, bus.StatusDelivered, 2
			switch action {
			case "nack":
				want, wantLead, releases = bus.StatusQueued, bus.StatusQueued, 0
			case "reply":
				wantLead = bus.StatusReplied
			case "ack":
				var ids []string
				for len(events) > 0 {
					if e := <-events; e.Type == bus.StatusDelivered {
						ids = append(ids, e.ID)
					}
				}
				slices.Sort(ids)
				if !slices.Equal(ids, []string{"lead", "old"}) {
					t.Errorf("delivered events: %v", ids)
				}
			}
			if got := f.releases(); len(got) != releases {
				t.Errorf("release rows: %v", got)
			}
			for id, status := range map[string]string{"old": want, "lead": wantLead} {
				if r := f.row(id); r.status != status || r.lease != 0 {
					t.Errorf("%s after %s: %+v", id, action, r)
				}
			}
		})
	}
}

func TestTriageRefoldsExpiredRowsIntoANewLead(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	for _, id := range []string{"old", "first-lead"} {
		f.add(id, "t", "alice", "p3", "status", "running", "")
	}
	f.now = f.now.Add(bus.DigestEvery)
	first, _ := f.claim(positionedTriage, "first-lead")
	f.now = f.now.Add(bus.DigestEvery)
	f.add("new-lead", "t", "alice", "p3", "status", "running", "")
	f.now = f.now.Add(bus.Coalesce)
	second, _ := f.claim(positionedTriage, "new-lead")
	if m := second[0]; m.Folded != 2 || m.Trail != "running x3" {
		t.Fatalf("new lead = %+v", m)
	}
	f.request("POST", fmt.Sprintf("/v1/messages/first-lead/ack?lease_until=%d", first[0].LeaseUntil), 204)
	if r := f.row("first-lead"); r.status != bus.StatusClaimed || r.lease != second[0].LeaseUntil {
		t.Fatalf("stale ack moved first lead: %+v", r)
	}
	f.request("POST", fmt.Sprintf("/v1/messages/new-lead/ack?lease_until=%d", second[0].LeaseUntil), 204)
	for _, id := range []string{"old", "first-lead", "new-lead"} {
		if r := f.row(id); r.status != bus.StatusDelivered || r.lease != 0 {
			t.Errorf("%s left unsettled: %+v", id, r)
		}
	}
}
