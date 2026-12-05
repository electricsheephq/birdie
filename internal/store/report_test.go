package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func TestReportCountsEveryInboxMetric(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inbox.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	since := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	until := since.Add(time.Hour)
	second, minute := time.Second, time.Minute
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []bus.Session{
		{Agent: "alice", ID: "work", Name: "main", ActiveAt: since, LastSeen: since},
		{Agent: "carol", ID: "work", Name: "research", ActiveAt: since, LastSeen: since},
		{Agent: "bob", ID: "reader", Name: "inbox", ActiveAt: since, LastSeen: since},
	} {
		check(st.UpsertSession(ctx, s))
	}
	const sentinel = "SECRET-CONTENT-7f3a"
	for _, f := range []struct {
		id, thread, parent, from, to, session, priority, kind string
		size                                                  int
		created                                               time.Duration
	}{
		{"old", "old", "", "bob", "carol", "", "", "", 200, -minute},
		{"first", "first", "", "alice", "bob", "work", "p0", "", 199, 0},
		{"second", "first", "", "alice", "bob", "work", "p1", "task", 1023, 10 * second},
		{"third", "old", "old", "carol", "bob", "work", "p3", "task", 1024, 2 * minute},
		{"fourth", "fourth", "", "alice", "bob", "", "", "", 4096, 3 * minute},
		{"fifth", "first", "second", "carol", "bob", "deleted", "p1", "notice", 200, 4 * minute},
		{"other", "other", "", "dave", "frank", "", "", "", 199, 5 * minute},
		{"self", "self", "", "bob", "bob", "", "p0", "hidden", 199, 6 * minute},
		{"system", "system", "", bus.SystemSender, "bob", "", "p0", "hidden", 199, 7 * minute},
		{"legacy", "legacy", "", bus.LegacySystemSender, "bob", "", "p0", "hidden", 199, 8 * minute},
		{"edge", "edge", "", "eve", "bob", "", "p0", "hidden", 199, time.Hour},
		{"acted", "first", "", "bob", "alice", "", "", "", 199, 2 * time.Hour},
		{"too_late", "old", "", "bob", "carol", "", "", "", 199, 24*time.Hour + 4*minute + time.Millisecond},
	} {
		m := bus.Message{ID: "msg_" + f.id, ThreadID: "thr_" + f.thread, From: f.from, To: f.to,
			FromSession: f.session, Priority: f.priority, Status: bus.StatusQueued, CreatedAt: since.Add(f.created),
			Content: sentinel + strings.Repeat("x", f.size-len(sentinel)), Meta: map[string]string{"other": "SECRET-META-9b1c"}}
		if f.parent != "" {
			m.InReplyTo = "msg_" + f.parent
		}
		if f.kind != "" {
			m.Meta["kind"] = f.kind
		}
		if f.id == "third" {
			m.Held = "held for the inbox"
		}
		check(st.InsertMessage(ctx, m))
	}
	check(st.MarkDelivered(ctx, "msg_first", since.Add(minute)))
	ok, err := st.MarkReplied(ctx, "msg_first", "bob", "", false)
	check(err)
	if !ok {
		t.Fatal("fixture message was not marked replied")
	}
	check(st.MarkDelivered(ctx, "msg_second", since.Add(70*second)))
	check(st.MarkDelivered(ctx, "msg_fifth", since.Add(6*minute)))
	released, _, err := st.ClaimInbox(ctx, bus.ClaimFilter{Agent: "bob", Session: "reader", Thread: "thr_old",
		At: bus.Turn, Digest: minute, Limit: 1, Unpinned: true}, since.Add(4*minute))
	check(err)
	if len(released) != 1 || released[0].ID != "msg_third" {
		t.Fatalf("fixture did not release the digest message: %d rows", len(released))
	}
	check(st.Close())

	report, err := store.ReadInboxReport(ctx, path, "", since, until, until.Add(24*time.Hour))
	check(err)
	if !report.Since.Equal(since) || !report.Until.Equal(until) || len(report.Recipients) != 2 {
		t.Fatalf("wrong window or recipient count: %+v", report)
	}
	assertReportJSON(t, report.Recipients[0], `{
	  "recipient":"bob", "total":5, "excluded_self":1, "excluded_system":2,
	  "answered":{"name":"replied","count":1,"share":0.2000}, "not_answered":4,
	  "delivery_wakes":3, "back_to_back":1,
	  "sections":{
	    "priority":[
	      {"name":"p1","count":2,"share":0.4000,"holding":{"released":0,"held":0,"delivered":2,"avg_minutes":1.5,"max_minutes":2}},
	      {"name":"p0","count":1,"share":0.2000,"holding":{"released":0,"held":0,"delivered":1,"avg_minutes":1,"max_minutes":1}},
	      {"name":"p3","count":1,"share":0.2000,"holding":{"released":1,"held":1,"delivered":1,"avg_minutes":2,"max_minutes":2}},
	      {"name":"unranked","count":1,"share":0.2000,"holding":{"released":0,"held":0,"delivered":0,"avg_minutes":null,"max_minutes":null}}],
	    "kind":[{"name":"none","count":2},{"name":"task","count":2},{"name":"notice","count":1}],
	    "senders":[
	      {"name":"alice","count":3,"sessions":[{"name":"main","count":2},{"name":"(no session)","count":1}],
	        "priorities":[{"name":"p0","count":1},{"name":"p1","count":1},{"name":"unranked","count":1}],"deliveries":1,"alone":1},
	      {"name":"carol","count":2,"sessions":[{"name":"(no session)","count":1},{"name":"research","count":1}],
	        "priorities":[{"name":"p1","count":1},{"name":"p3","count":1}],"deliveries":2,"alone":2}],
	    "shape":[{"name":"new_thread","count":2,"replied":1},{"name":"reply_other","count":1,"replied":0},
	      {"name":"reply_to_recipient","count":1,"replied":0},{"name":"thread_followup","count":1,"replied":0}],
	    "size":[{"name":"under 200 B","count":1},{"name":"under 1 KB","count":2},{"name":"under 4 KB","count":1},{"name":"4 KB or more","count":1}],
	    "no_action_by_sender":[{"name":"carol","count":1,"eligible":2,"share":0.5000,"pending":0},{"name":"alice","count":0,"eligible":2,"share":0.0000,"pending":0}],
	    "no_action_by_kind":[{"name":"task","count":1,"eligible":2,"share":0.5000,"pending":0},{"name":"none","count":0,"eligible":1,"share":0.0000,"pending":0},
	      {"name":"notice","count":0,"eligible":1,"share":0.0000,"pending":0}]}}`)
	assertReportJSON(t, report.Recipients[1], `{
	  "recipient":"frank", "total":1, "excluded_self":0, "excluded_system":0,
	  "answered":{"name":"replied","count":0,"share":0.0000}, "not_answered":1, "delivery_wakes":0, "back_to_back":0,
	  "sections":{
	    "priority":[
	      {"name":"unranked","count":1,"share":1.0000,"holding":{"released":0,"held":0,"delivered":0,"avg_minutes":null,"max_minutes":null}},
	      {"name":"p0","count":0,"share":0.0000,"holding":{"released":0,"held":0,"delivered":0,"avg_minutes":null,"max_minutes":null}},
	      {"name":"p1","count":0,"share":0.0000,"holding":{"released":0,"held":0,"delivered":0,"avg_minutes":null,"max_minutes":null}},
	      {"name":"p3","count":0,"share":0.0000,"holding":{"released":0,"held":0,"delivered":0,"avg_minutes":null,"max_minutes":null}}],
	    "kind":[{"name":"none","count":1}],
	    "senders":[{"name":"dave","count":1,"sessions":[{"name":"(no session)","count":1}],
	      "priorities":[{"name":"unranked","count":1}],"deliveries":0,"alone":0}],
	    "shape":[{"name":"new_thread","count":1,"replied":0},{"name":"reply_other","count":0,"replied":0},
	      {"name":"reply_to_recipient","count":0,"replied":0},{"name":"thread_followup","count":0,"replied":0}],
	    "size":[{"name":"under 200 B","count":1},{"name":"under 1 KB","count":0},{"name":"under 4 KB","count":0},{"name":"4 KB or more","count":0}],
	    "no_action_by_sender":[{"name":"dave","count":0,"eligible":0,"pending":0}],
	    "no_action_by_kind":[{"name":"none","count":0,"eligible":0,"pending":0}]}}`)
}

func assertReportJSON(t *testing.T, actual any, expected string) {
	t.Helper()
	actualJSON, err := json.Marshal(actual)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(s string) any {
		t.Helper()
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		var value any
		if err := d.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if got, want := decode(string(actualJSON)), decode(expected); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s\nwant %s", actualJSON, expected)
	}
}

func TestReportUsesThePredecessorInTheRecipientsView(t *testing.T) {
	for _, tt := range []struct {
		name string
		mail [][2]string
		want int
	}{
		{"ignores system notices", [][2]string{{"alice", "bob"}, {bus.SystemSender, "bob"}, {"alice", "bob"}}, 1},
		{"ignores legacy notices", [][2]string{{"alice", "bob"}, {bus.LegacySystemSender, "bob"}, {"alice", "bob"}}, 1},
		{"ignores mail to another recipient", [][2]string{{"alice", "carol"}, {"alice", "bob"}}, 0},
		{"sees the recipients reply", [][2]string{{"alice", "bob"}, {"bob", "alice"}, {"alice", "bob"}}, 0},
		{"ignores self-addressed mail", [][2]string{{"alice", "bob"}, {"bob", "bob"}, {"alice", "bob"}}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "bus.db")
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			now := time.Now().UTC().Truncate(time.Millisecond)
			for i, pair := range tt.mail {
				m := bus.Message{ID: fmt.Sprintf("msg_%d", i), ThreadID: "thr_0", From: pair[0], To: pair[1],
					Status: bus.StatusQueued, CreatedAt: now.Add(-time.Duration(len(tt.mail)-i) * time.Second)}
				if err := st.InsertMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			r, err := store.ReadInboxReport(ctx, path, "bob", now.Add(-time.Second), now, now)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Recipients[0].BackToBack; got != tt.want {
				t.Fatalf("back-to-back = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestReportOrdersSizeBucketsAndCountsUTF8Bytes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC().Truncate(time.Millisecond)
	m := bus.Message{ID: "msg_cjk", ThreadID: "thr_cjk", From: "alice", To: "bob", Status: bus.StatusQueued,
		CreatedAt: now, Content: strings.Repeat("界", 150)}
	if err := st.InsertMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	r, err := store.ReadInboxReport(ctx, path, "bob", now, now.Add(time.Second), now)
	if err != nil {
		t.Fatal(err)
	}
	assertReportJSON(t, r.Recipients[0].Sections["size"], `[
	  {"name":"under 200 B","count":0}, {"name":"under 1 KB","count":1},
	  {"name":"under 4 KB","count":0}, {"name":"4 KB or more","count":0}]`)
}

func TestReportReadsDatabaseWithoutChangingItsBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report #1?.db")
	// Seed at a plain path using the daemon's normal URI, then test report URI escaping.
	plain := filepath.Join(filepath.Dir(path), "bus.db")
	st, err := store.Open(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(plain, path); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("unexpected fixture sidecar: %v", err)
		}
	}
	fingerprint := func() (int, [32]byte) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return len(data), sha256.Sum256(data)
	}
	size, hash := fingerprint()
	now := time.Now()
	if _, err := store.ReadInboxReport(context.Background(), path, "", now.Add(-time.Hour), now, now); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if info, err := os.Stat(path + suffix); err == nil {
			t.Logf("read-only open left a %s sidecar of %d bytes", suffix, info.Size())
		}
	}
	if gotSize, gotHash := fingerprint(); gotSize != size || gotHash != hash {
		t.Fatalf("database changed: size %d to %d, SHA-256 %x to %x", size, gotSize, hash, gotHash)
	}
}

func TestReportRanksTopSendersAndSessionsWithOthers(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC().Truncate(time.Millisecond)
	for i := range 14 {
		agent := fmt.Sprintf("sender-%02d", i)
		id := fmt.Sprintf("session-%02d", i)
		if err := st.UpsertSession(ctx, bus.Session{Agent: "main", ID: id, Name: id, ActiveAt: now, LastSeen: now}); err != nil {
			t.Fatal(err)
		}
		for _, from := range []string{"main", agent} {
			m := bus.Message{ID: "msg_" + from + id, ThreadID: "thr_" + from + id, From: from, To: "bob",
				FromSession: id, Status: bus.StatusQueued, CreatedAt: now,
				Content: "SECRET-CONTENT-7f3a", Meta: map[string]string{"other": "SECRET-META-9b1c"}}
			if err := st.InsertMessage(ctx, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	walBefore, err := os.ReadFile(path + "-wal")
	if err != nil || len(walBefore) == 0 {
		t.Fatalf("expected committed data in the fixture WAL: %v", err)
	}
	r, err := store.ReadInboxReport(ctx, path, "bob", now, now.Add(time.Millisecond), now)
	if err != nil {
		t.Fatal(err)
	}
	walAfter, err := os.ReadFile(path + "-wal")
	if err != nil || !bytes.Equal(walBefore, walAfter) {
		t.Fatalf("report changed the existing WAL: %v", err)
	}
	got := r.Recipients[0].Sections["senders"]
	if len(got) != 13 || got[0].Name != "main" || got[0].Count != 14 || got[1].Name != "others" || got[1].Count != 3 {
		t.Fatalf("unexpected sender ranking: %+v", got)
	}
	sessions := got[0].Sessions
	if len(sessions) != 13 || sessions[0].Name != "others" || sessions[0].Count != 2 {
		t.Fatalf("unexpected session ranking: %+v", sessions)
	}
	for i := range 12 {
		if sessions[i+1].Name != fmt.Sprintf("session-%02d", i) || sessions[i+1].Count != 1 {
			t.Fatalf("session rank %d: %+v", i+1, sessions[i+1])
		}
		if i < 11 && (got[i+2].Name != fmt.Sprintf("sender-%02d", i) || got[i+2].Count != 1) {
			t.Fatalf("sender rank %d: %+v", i+2, got[i+2])
		}
	}
}

func TestReportCountsEachSendersPrioritiesAndSharedDeliveries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	since := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	send := func(id, from, priority string, delivered time.Duration) {
		t.Helper()
		m := bus.Message{ID: "msg_" + id, ThreadID: "thr_" + id, From: from, To: "bob", Priority: priority,
			Status: bus.StatusQueued, CreatedAt: since, Content: "x"}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if delivered >= 0 {
			if err := st.MarkDelivered(ctx, m.ID, since.Add(delivered)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// alice and carol share the delivery at 0-30 s; alice has two messages in it (one delivery).
	send("a1", "alice", "p1", 5*time.Second)
	send("a2", "alice", "p1", 20*time.Second)
	send("c1", "carol", "p3", 25*time.Second)
	// alice alone at 60-90 s; carol alone at 120-150 s; one of carol's is never delivered.
	send("a3", "alice", "p3", 61*time.Second)
	send("c2", "carol", "p0", 149*time.Second)
	send("c3", "carol", "", -1)
	// Mail to another recipient in carol's bucket doesn't stop carol being alone in bob's.
	other := bus.Message{ID: "msg_frank", ThreadID: "thr_frank", From: "dave", To: "frank", Status: bus.StatusQueued,
		CreatedAt: since, Content: "x"}
	if err := st.InsertMessage(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDelivered(ctx, other.ID, since.Add(140*time.Second)); err != nil {
		t.Fatal(err)
	}
	// 13 more senders push two of them into "others", whose priorities add up and whose deliveries are left out.
	for i := range 13 {
		priority := "p3"
		if i%2 == 0 {
			priority = "p1"
		}
		send(fmt.Sprintf("s%02d", i), fmt.Sprintf("sender-%02d", i), priority, time.Duration(300+30*i)*time.Second)
	}
	// All recipients, so frank's mail is in the window too.
	r, err := store.ReadInboxReport(ctx, path, "", since, since.Add(time.Hour), since.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Recipients) != 2 || r.Recipients[0].Recipient != "bob" {
		t.Fatalf("recipients: %+v", r.Recipients)
	}
	if got := r.Recipients[0].DeliveryWakes; got != 3+13 {
		t.Fatalf("delivery_wakes = %d", got)
	}
	senders := r.Recipients[0].Sections["senders"]
	assertReportJSON(t, senders[0], `{"name":"alice","count":3,"sessions":[{"name":"(no session)","count":3}],
	  "priorities":[{"name":"p1","count":2},{"name":"p3","count":1}],"deliveries":2,"alone":1}`)
	assertReportJSON(t, senders[1], `{"name":"carol","count":3,"sessions":[{"name":"(no session)","count":3}],
	  "priorities":[{"name":"p0","count":1},{"name":"p3","count":1},{"name":"unranked","count":1}],"deliveries":2,"alone":1}`)
	if len(senders) != 13 {
		t.Fatalf("senders = %d, want 12 and others", len(senders))
	}
	// others (3) ties with alice and carol on count and ranks after them by name.
	assertReportJSON(t, senders[2], `{"name":"others","count":3,"priorities":[{"name":"p1","count":2},{"name":"p3","count":1}]}`)
}

func TestReportSummarizesMailBetweenSessionsOfOneAgent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	since := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	// E is a second session named "pm", as after a restart that kept the name.
	for id, name := range map[string]string{"A": "pm", "B": "maint", "C": "other", "D": "solo", "E": "pm"} {
		if err := st.UpsertSession(ctx, bus.Session{Agent: "claude", ID: id, Name: name, ActiveAt: since, LastSeen: since}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(id, from, fromSession, to, toSession, priority string, delivered time.Duration) {
		t.Helper()
		m := bus.Message{ID: "msg_" + id, ThreadID: "thr_" + id, From: from, To: to, FromSession: fromSession,
			ToSession: toSession, Priority: priority, Status: bus.StatusQueued, CreatedAt: since, Content: "x"}
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if delivered >= 0 {
			if err := st.MarkDelivered(ctx, m.ID, since.Add(delivered)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 0-30 s: B gets mail from A (twice) and C, so neither is alone.
	send("ab1", "claude", "A", "claude", "B", "p1", 5*time.Second)
	send("ab2", "claude", "A", "claude", "B", "p3", 20*time.Second)
	send("cb", "claude", "C", "claude", "B", "p1", 25*time.Second)
	// 60-90 s: C gets mail from A and from another agent, so neither is alone.
	send("ac", "claude", "A", "claude", "C", "p3", 65*time.Second)
	send("ec", "eva", "", "claude", "C", "p1", 70*time.Second)
	// 120-150 s: A writes to C, and an unrouted eva message (no to_session) is taken by C in the same bucket.
	send("ac2", "claude", "A", "claude", "C", "p1", 125*time.Second)
	send("eu", "eva", "", "claude", "", "p1", -1)
	claimed, _, err := st.ClaimInbox(ctx, bus.ClaimFilter{Agent: "claude", Session: "C", Thread: "thr_eu",
		At: bus.Turn, Limit: 1, Unpinned: true}, since.Add(130*time.Second))
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim of the unrouted message: %d rows, %v", len(claimed), err)
	}
	// 180-210 s: D gets mail only from the two "pm" sessions, so "pm" is alone there (one delivery), even with
	// D writing to itself and with mail to another recipient and between another agent's sessions.
	send("ad1", "claude", "A", "claude", "D", "p3", 185*time.Second)
	send("ad2", "claude", "A", "claude", "D", "p3", 195*time.Second)
	send("ed", "claude", "E", "claude", "D", "p3", 200*time.Second)
	send("dd", "claude", "D", "claude", "D", "p1", 190*time.Second)
	send("frank", "eva", "", "frank", "", "p1", 186*time.Second)
	// Another agent's session that happens to share D's id doesn't share D's delivery.
	send("codex", "codex", "X", "codex", "D", "p1", 187*time.Second)
	// C alone wakes B in that bucket: a delivery to one session doesn't share with another session's.
	send("cb2", "claude", "C", "claude", "B", "p3", 205*time.Second)
	// 240-270 s: A's message with no to_session is taken by B: B is its receiving session, and A is alone there.
	send("au", "claude", "A", "claude", "", "p3", -1)
	claimed, _, err = st.ClaimInbox(ctx, bus.ClaimFilter{Agent: "claude", Session: "B", Thread: "thr_au",
		At: bus.Turn, Digest: time.Minute, Limit: 1, Unpinned: true}, since.Add(245*time.Second))
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim of the peer message without a to_session: %d rows, %v", len(claimed), err)
	}
	// B's message to A is never delivered.
	send("ba", "claude", "B", "claude", "A", "", -1)
	// All recipients, so frank's and codex's mail is in the window too.
	r, err := store.ReadInboxReport(ctx, path, "", since, since.Add(time.Hour), since.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got := r.Recipients[0]
	if len(r.Recipients) != 3 || got.Recipient != "claude" {
		t.Fatalf("recipients: %+v", r.Recipients)
	}
	if got.Total != 2 || got.ExcludedSelf != 12 || got.BetweenSessions != 11 {
		t.Fatalf("total %d, self %d, between sessions %d", got.Total, got.ExcludedSelf, got.BetweenSessions)
	}
	// eva shares 60-90 s and 120-150 s with mail between claude's own sessions, so it is never alone.
	assertReportJSON(t, got.Sections["senders"], `[{"name":"eva","count":2,"sessions":[{"name":"(no session)","count":2}],
	  "priorities":[{"name":"p1","count":2}],"deliveries":2,"alone":0}]`)
	assertReportJSON(t, got.Sections["between_sessions"], `[
	  {"name":"pm","count":8,"priorities":[{"name":"p1","count":2},{"name":"p3","count":6}],"deliveries":5,"alone":2},
	  {"name":"other","count":2,"priorities":[{"name":"p1","count":1},{"name":"p3","count":1}],"deliveries":2,"alone":1},
	  {"name":"maint","count":1,"priorities":[{"name":"unranked","count":1}],"deliveries":0,"alone":0}]`)
	assertReportJSON(t, got.Sections["between_sessions_to"],
		`[{"name":"maint","count":5},{"name":"solo","count":3},{"name":"other","count":2},{"name":"pm","count":1}]`)
	if _, ok := got.Sections["peer_to"]; ok {
		t.Fatal("internal peer_to section leaked into the report")
	}
}
