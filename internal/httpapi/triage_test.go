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

func (f *triageInbox) claim(query string, want ...string) ([]bus.Message, string) {
	f.t.Helper()
	raw := f.request("GET", "/v1/inbox?push=1&session=desk&lease=5"+query, 200)
	var out struct{ Messages []bus.Message }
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

const quietTurnClaim = "&at=turn&triage=1&digest=2400"

func (f *triageInbox) reportActiveAt(active time.Time) {
	f.t.Helper()
	if err := f.b.ReportSession(context.Background(), "bob", "desk", bus.SessionInput{
		Name: "work", Tier: bus.TierPush, ActiveAt: active,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func TestATriageDigestWaitsForAPauseUntilTheOldestUpdateIsFiftyMinutesOld(t *testing.T) {
	for _, tc := range []struct {
		name          string
		age, ownerAge time.Duration
		want          []string
	}{
		{"due during a conversation", 40 * time.Minute, time.Minute, nil},
		{"due after a pause", 40 * time.Minute, 6 * time.Minute, []string{"update"}},
		{"one millisecond before the limit", 50*time.Minute - time.Millisecond, time.Minute, nil},
		{"at the limit during a conversation", 50 * time.Minute, time.Minute, []string{"update"}},
		{"not due during a conversation", 39 * time.Minute, time.Minute, nil},
		{"not due after a pause", 39 * time.Minute, 6 * time.Minute, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTriageInbox(t)
			f.setting("triage", "on")
			f.add("update", "t", "alice", "p3", "status", "running", "")
			f.now = f.now.Add(tc.age)
			f.reportActiveAt(f.now)
			f.claim(quietTurnClaim+fmt.Sprintf("&owner_at=%d", f.now.Add(-tc.ownerAge).UnixMilli()), tc.want...)
		})
	}
}

func TestAStrandedOwnerTurnCannotWakeAColdTriageSession(t *testing.T) {
	for _, signal := range []string{"", "&owner_busy=1"} {
		f := newTriageInbox(t)
		f.setting("triage", "on")
		start := f.now
		f.now = start.Add(30 * time.Minute)
		f.add("update", "t", "alice", "p3", "status", "running", "")
		f.now = start.Add(75 * time.Minute)
		f.reportActiveAt(start)
		// The legacy turn gate also keeps a due P3 behind the cold cache.
		f.claim("&at=turn&digest=2400")
		query := quietTurnClaim + fmt.Sprintf("&owner_at=%d", start.UnixMilli()) + signal
		f.claim(query)
		f.now = start.Add(80 * time.Minute)
		f.reportActiveAt(start)
		f.claim(query)
		if got := f.row("update"); got.status != bus.StatusQueued || got.release != 0 {
			t.Fatalf("cold update = %+v, want queued without a release", got)
		}
	}
}

func TestADueDigestReleasesBeforeAStrandedOwnerTurnGoesCold(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	start := f.now
	f.now = start.Add(5 * time.Minute)
	f.add("update", "t", "alice", "p3", "status", "running", "")
	query := quietTurnClaim + fmt.Sprintf("&owner_at=%d", start.UnixMilli())
	f.now = start.Add(45 * time.Minute)
	f.claim(query+"&owner_busy=1", "update")
	f.request("POST", "/v1/messages/update/ack", 204)
	for _, minute := range []int{50, 55} {
		f.now = start.Add(time.Duration(minute) * time.Minute)
		f.claim(query)
	}
}

func TestTheQuietHoldDoesNotReleaseEarlyOrCarryADueDigestIntoTheCold(t *testing.T) {
	const step = 5 * time.Minute
	for arrival := time.Duration(0); arrival <= time.Hour; arrival += step {
		for end := time.Duration(0); end <= time.Hour; end += step {
			for _, busy := range []bool{false, true} {
				name := fmt.Sprintf("arrival=%s/end=%s/busy=%t", arrival, end, busy)
				t.Run(name, func(t *testing.T) {
					checkQuietDigestTimeline(t, arrival, end, busy, step)
				})
			}
		}
	}
}

func checkQuietDigestTimeline(t *testing.T, arrival, end time.Duration, busy bool, step time.Duration) {
	t.Helper()
	const digest = 40 * time.Minute
	legacy, triage := newTriageInbox(t), newTriageInbox(t)
	triage.setting("triage", "on")
	start := triage.now
	activeAt, ownerAt := start, start
	legacy.reportActiveAt(activeAt)
	triage.reportActiveAt(activeAt)
	dueAt := start.Add(arrival + digest)
	// An idle session still gets the update once it is IdleRelease old.
	idleDue := start.Add(arrival + bus.IdleRelease)
	ageLimit := start.Add(arrival + bus.MaxDigest)
	legacyReleased, triageReleased := false, false
	claim := func(f *triageInbox, enabled bool, ownerBusy bool) bool {
		t.Helper()
		messages, err := f.b.ReceiveFor(context.Background(), bus.ReceiveInput{
			Agent: "bob", Session: "desk", At: bus.Turn, Digest: digest, Push: true, Lease: 5 * time.Second,
			Triage: enabled, OwnerAt: ownerAt, OwnerBusy: ownerBusy,
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(messages) != 0
	}
	for elapsed := time.Duration(0); elapsed <= 2*time.Hour; elapsed += step {
		now := start.Add(elapsed)
		legacy.now, triage.now = now, now
		if end > 0 && elapsed == end {
			ownerAt = now
		}
		if elapsed == arrival {
			for _, f := range []*triageInbox{legacy, triage} {
				f.add("update", "t", "alice", "p3", "status", "running", "")
			}
		}
		ownerBusy := busy && (end == 0 || elapsed < end) && elapsed < bus.MaxDigest
		// Both claims use the same due rule. There is no previous digest in this timeline.
		due := !now.Before(dueAt)
		if !legacyReleased {
			legacyReleased = claim(legacy, false, ownerBusy)
			if want := due && (now.Sub(activeAt) <= bus.CacheIdle || !now.Before(idleDue)); legacyReleased != want {
				t.Fatalf("untriaged release at S+%s = %t, want %t", elapsed, legacyReleased, want)
			}
		}
		// Triage uses lastWarm = max(active_at, owner_at). The untriaged claim
		// reads active_at only, which Hermes reports at turn starts only.
		lastWarm := activeAt
		if ownerAt.After(lastWarm) {
			lastWarm = ownerAt
		}
		warm := now.Sub(lastWarm) <= bus.CacheIdle
		if !triageReleased && claim(triage, true, ownerBusy) {
			if !due {
				t.Fatalf("triage released early at S+%s, due at S+%s", elapsed, dueAt.Sub(start))
			}
			if !warm && now.Before(idleDue) {
				t.Fatalf("triage released in a cold session at S+%s, before it was an hour old", elapsed)
			}
			triageReleased = true
		}
		if !warm && !now.Before(idleDue) && !triageReleased {
			t.Fatalf("triage still held an update an hour old in a cold session at S+%s", elapsed)
		}
		if due && warm && !triageReleased {
			pause := !ownerBusy && now.Sub(ownerAt) >= bus.QuietGap
			warmMargin := lastWarm.Add(bus.CacheIdle - bus.QuietGap)
			if pause || !now.Before(warmMargin) || !now.Before(ageLimit) {
				t.Fatalf("triage still held a due digest at S+%s (pause=%t, warm margin S+%s, age limit S+%s)",
					elapsed, pause, warmMargin.Sub(start), ageLimit.Sub(start))
			}
		}
	}
}

func TestALongOwnerTurnHoldsADueTriageDigestUntilTheOldestUpdateIsFiftyMinutesOld(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	start := f.now
	f.now = start.Add(5 * time.Minute)
	f.add("update", "t", "alice", "p3", "status", "running", "")
	// The warmth margin is at S+60m, after the update reaches age 50m at S+55m.
	ownerAt := start.Add(15 * time.Minute)
	query := quietTurnClaim + fmt.Sprintf("&owner_at=%d&owner_busy=1", ownerAt.UnixMilli())
	f.now = start.Add(45 * time.Minute)
	f.reportActiveAt(start)
	f.claim(query)
	m, err := f.b.Send(context.Background(), "alice", bus.SendInput{To: "bob/desk", Content: "another update", Priority: "p3"})
	if err != nil || m.Cost != "held" {
		t.Fatalf("send cost = %q, err = %v, want held with the saved busy position", m.Cost, err)
	}
	f.now = start.Add(55*time.Minute - time.Millisecond)
	f.reportActiveAt(start)
	f.claim(query)
	f.now = start.Add(55 * time.Minute)
	f.reportActiveAt(start)
	f.claim(query, "update", m.ID)
}

func TestAPauseReleasesADueTriageDigest(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("update", "t", "alice", "p3", "status", "running", "")
	start := f.now
	f.now = f.now.Add(40 * time.Minute)
	f.reportActiveAt(start)
	query := quietTurnClaim + fmt.Sprintf("&owner_at=%d", f.now.Add(-6*time.Minute).UnixMilli())
	f.claim(query + "&owner_busy=1")
	f.claim(query, "update")
}

func TestReadyMailCarriesATriageDigestDuringAnOwnerTurn(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("update", "t", "alice", "p3", "status", "running", "")
	f.now = f.now.Add(40 * time.Minute)
	f.reportActiveAt(f.now)
	query := quietTurnClaim + fmt.Sprintf("&owner_at=%d", f.now.UnixMilli())
	f.claim(query)
	f.add("answer", "t", "alice", "p1", "result", "", "")
	f.now = f.now.Add(bus.Coalesce)
	f.claim(query, "answer", "update")
}

func TestTheTriageTurnSenderNoteAccountsForOwnerActivity(t *testing.T) {
	for _, tc := range []struct {
		name string
		idle time.Duration
		want string
	}{
		{"warm", 0, "held until digest, about %s, or by %s if its owner is mid-conversation"},
		{"cold", bus.CacheIdle + time.Minute, "held: goes in its next digest (one every 40 minutes) while it is active, otherwise within an hour"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTriageInbox(t)
			f.setting("triage", "on")
			active := f.now
			f.now = f.now.Add(tc.idle)
			f.reportActiveAt(active)
			f.claim(quietTurnClaim)
			m, err := f.b.Send(context.Background(), "alice", bus.SendInput{To: "bob/desk", Content: "an update", Priority: "p3"})
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if tc.name == "warm" {
				want = fmt.Sprintf(want, f.now.Add(40*time.Minute).Local().Format("15:04"), f.now.Add(bus.MaxDigest).Local().Format("15:04"))
			}
			if m.Note != want || m.Cost != "held" {
				t.Fatalf("note = %q, cost = %q, want %q and held", m.Note, m.Cost, want)
			}
		})
	}
}

func TestTriageOffAndOldClientsKeepTheIdenticalClaim(t *testing.T) {
	type observation struct {
		claims, text []string
		note         string
		rows         []claimRow
		releases     [][4]int64
	}
	run := func(t *testing.T, setting, query string, digest time.Duration, ownerSignal bool) observation {
		f := newTriageInbox(t)
		f.setting("triage", setting)
		claim := func(want ...string) ([]bus.Message, string) {
			q := query
			if ownerSignal {
				q += fmt.Sprintf("&owner_at=%d&owner_busy=1", f.now.UnixMilli())
			}
			return f.claim(q, want...)
		}
		_, initial := claim()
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
		want := []string{"old", "new", "failure"}
		// Eleven fyi would get the fyi footer and a "+N more" cap if triage leaked.
		for i := range 11 {
			id := fmt.Sprintf("fyi-%02d", i)
			f.add(id, "t", "alice", "p3", "fyi", "", "")
			want = append(want, id)
		}
		out := observation{claims: []string{initial}, note: note.Note}
		if digest == 0 {
			f.add("ready", "t", "alice", "p1", "", "", "")
			f.now = f.now.Add(bus.Coalesce)
			want = append([]string{"ready"}, want...)
		} else {
			f.now = f.now.Add(bus.DigestEvery)
			_, beforeDigest := claim()
			out.claims = append(out.claims, beforeDigest)
			f.now = f.now.Add(digest - bus.DigestEvery)
		}
		msgs, raw := claim(want...)
		out.claims = append(out.claims, raw)
		out.releases = f.releases()
		for _, m := range msgs {
			out.text = append(out.text, mcpserver.PushText(m))
			out.rows = append(out.rows, f.row(m.ID))
		}
		return out
	}
	for _, leg := range []struct {
		name, position string
		digest         time.Duration
	}{
		{"boundary", "&at=boundary", 0}, {"turn", "&at=turn&digest=2400", 40 * time.Minute},
	} {
		t.Run(leg.name, func(t *testing.T) {
			want := run(t, "", leg.position, leg.digest, false)
			for _, body := range want.claims {
				for _, key := range []string{"trail", "folded", "more", "digest"} {
					if strings.Contains(body, fmt.Sprintf("%q:", key)) {
						t.Errorf("legacy claim contains %q: %s", key, body)
					}
				}
			}
			for _, text := range want.text {
				for _, marker := range []string{"Digest:", "Status trail", "more on this thread", "For information:"} {
					if strings.Contains(text, marker) {
						t.Errorf("legacy PushText contains %q: %s", marker, text)
					}
				}
			}
			capable := leg.position + "&triage=1"
			for _, tc := range [][2]string{{"", capable}, {"off", capable}, {"on", leg.position}} {
				for _, ownerSignal := range []bool{false, true} {
					if got := run(t, tc[0], tc[1], leg.digest, ownerSignal); !reflect.DeepEqual(got, want) {
						t.Errorf("setting %q, query %q, owner signal=%t changed the baseline: got %+v, want %+v", tc[0], tc[1], ownerSignal, got, want)
					}
				}
			}
		})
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
	if msgs[1].More != 5 || msgs[1].Digest {
		t.Fatalf("ready row = %+v, want more=5 including both capped status rows", msgs[1])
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

func TestTriageDoesNotCapFYIsIntoAReclaimedReadyRow(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("ready", "t", "alice", "p1", "", "", "")
	f.now = f.now.Add(bus.Coalesce)
	f.claim(positionedTriage, "ready")

	want := []string{"ready"}
	for i := range 13 {
		id := fmt.Sprintf("fyi-%02d", i)
		f.add(id, "t", "alice", "p3", "fyi", "", "")
		want = append(want, id)
	}
	f.now = f.now.Add(6 * time.Second)
	msgs, _ := f.claim(positionedTriage, want...)
	if msgs[0].More != 0 {
		t.Errorf("reclaimed ready row more = %d, want 0", msgs[0].More)
	}
	f.request("POST", "/v1/messages/ready/ack", 204)
	if row := f.row("ready"); row.status != bus.StatusDelivered {
		t.Errorf("ready after ack: %+v", row)
	}
	for _, id := range want[1:] {
		if row := f.row(id); row.status != bus.StatusClaimed {
			t.Errorf("%s followed the ready row's ack: %+v", id, row)
		}
	}
}

func TestTriageDoesNotCapFYIsIntoAReturnedReadyRow(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("ready", "t", "alice", "p1", "", "", "")
	f.now = f.now.Add(bus.Coalesce)
	first, _ := f.claim(positionedTriage, "ready")

	f.now = f.now.Add(601 * time.Second)
	f.request("POST", fmt.Sprintf("/v1/messages/ready/nack?lease_until=%d", first[0].LeaseUntil), 204)
	if row := f.row("ready"); row.status != bus.StatusQueued || row.takenBy != "desk" {
		t.Fatalf("ready after nack: %+v", row)
	}
	want := []string{"ready"}
	for i := range 13 {
		id := fmt.Sprintf("fyi-%02d", i)
		f.add(id, "t", "alice", "p3", "fyi", "", "")
		want = append(want, id)
	}
	f.now = f.now.Add(bus.Coalesce)
	msgs, _ := f.claim(positionedTriage, want...)
	if msgs[0].More != 0 {
		t.Errorf("returned ready row more = %d, want 0", msgs[0].More)
	}
	f.request("POST", "/v1/messages/ready/ack", 204)
	if row := f.row("ready"); row.status != bus.StatusDelivered {
		t.Errorf("ready after ack: %+v", row)
	}
	for _, id := range want[1:] {
		if row := f.row(id); row.status != bus.StatusClaimed {
			t.Errorf("%s followed the ready row's ack: %+v", id, row)
		}
	}
}

func TestTriageDoesNotFoldIntoTheNewestStatusWhenItWasReturned(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	f.add("older", "t", "alice", "p3", "status", "running", "")
	f.add("newest", "t", "alice", "p3", "status", "running", "")
	f.now = f.now.Add(bus.DigestEvery)
	first, _ := f.claim(positionedTriage, "newest")
	f.now = f.now.Add(bus.DigestEvery)
	f.request("POST", fmt.Sprintf("/v1/messages/newest/nack?lease_until=%d", first[0].LeaseUntil), 204)

	msgs, _ := f.claim(positionedTriage, "older", "newest")
	if m := msgs[1]; m.Folded != 0 || m.Trail != "" {
		t.Errorf("returned status: folded=%d, trail=%q", m.Folded, m.Trail)
	}
	f.request("POST", "/v1/messages/newest/ack", 204)
	if row := f.row("newest"); row.status != bus.StatusDelivered {
		t.Errorf("newest after ack: %+v", row)
	}
	if row := f.row("older"); row.status != bus.StatusClaimed {
		t.Errorf("older followed the newest row's ack: %+v", row)
	}
}

func TestTriageKeepsANewerReclaimedStatusVisibleWithoutATrail(t *testing.T) {
	f := newTriageInbox(t)
	f.add("blocked", "t", "alice", "p3", "status", "blocked", "")
	f.add("fresh", "t", "alice", "p3", "status", "running", "")
	f.add("reclaimed", "t", "alice", "p3", "status", "running", "")
	f.now = f.now.Add(bus.DigestEvery)
	f.claim(positionedTriage, "blocked", "fresh", "reclaimed")
	f.request("POST", "/v1/messages/fresh/nack", 204)

	f.setting("triage", "on")
	f.now = f.now.Add(bus.DigestEvery)
	msgs, _ := f.claim(positionedTriage, "blocked", "fresh", "reclaimed")
	if m := msgs[2]; m.Folded != 0 || m.Trail != "" {
		t.Errorf("newer reclaimed status: folded=%d, trail=%q", m.Folded, m.Trail)
	}
}

func TestTriageShowsATrailForDistinctStatesOrAnActualFold(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		want          []string
		trail         string
	}{
		{"failing", "failing", []string{"first", "second"}, ""},
		{"blocked", "failing", []string{"first", "second"}, "blocked -> failing"},
		{"running", "running", []string{"second"}, "running x2"},
	} {
		t.Run(tc.first+"/"+tc.second, func(t *testing.T) {
			f := newTriageInbox(t)
			f.setting("triage", "on")
			f.add("first", "t", "alice", "p3", "status", tc.first, "")
			f.add("second", "t", "alice", "p3", "status", tc.second, "")
			f.now = f.now.Add(bus.DigestEvery)
			msgs, _ := f.claim(positionedTriage, tc.want...)
			if got := msgs[len(msgs)-1].Trail; got != tc.trail {
				t.Errorf("trail = %q, want %q", got, tc.trail)
			}
		})
	}
}
