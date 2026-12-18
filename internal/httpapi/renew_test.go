package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRenewComparesTheCurrentLeaseAndExtendsTheWholeFold(t *testing.T) {
	f := newTriageInbox(t)
	f.setting("triage", "on")
	for _, id := range []string{"old", "lead"} {
		f.add(id, "t", "alice", "p3", "status", "running", "")
	}
	f.now = f.now.Add(60 * time.Minute)
	msgs, _ := f.claim(positionedTriage, "lead")
	lease := msgs[0].LeaseUntil
	path := fmt.Sprintf("/v1/messages/lead/renew?lease_until=%d", lease)
	f.request("POST", path+"&lease=0", http.StatusBadRequest)
	f.request("POST", "/v1/messages/lead/renew", http.StatusBadRequest)

	var result struct {
		LeaseUntil int64 `json:"lease_until"`
	}
	if err := json.Unmarshal([]byte(f.request("POST", path, http.StatusOK)), &result); err != nil {
		t.Fatal(err)
	}
	want := f.now.Add(120 * time.Second).UnixMilli()
	if result.LeaseUntil != want {
		t.Fatalf("default renewal = %d, want %d", result.LeaseUntil, want)
	}
	f.request("POST", path, http.StatusConflict)
	path = fmt.Sprintf("/v1/messages/lead/renew?lease_until=%d&lease=1000", result.LeaseUntil)
	if err := json.Unmarshal([]byte(f.request("POST", path, http.StatusOK)), &result); err != nil {
		t.Fatal(err)
	}
	want = f.now.Add(600 * time.Second).UnixMilli()
	for _, id := range []string{"lead", "old"} {
		if r := f.row(id); r.status != "claimed" || r.lease != want || result.LeaseUntil != want {
			t.Errorf("%s after capped renewal = %+v, response = %d, want claimed until %d", id, r, result.LeaseUntil, want)
		}
	}
}

func TestRenewRejectsADeadlineThatDoesNotExtendTheClaim(t *testing.T) {
	f := newTriageInbox(t)
	f.add("message", "t", "alice", "p1", "", "", "")
	msgs, _ := f.claim("", "message")
	lease := msgs[0].LeaseUntil
	seconds := (lease - f.now.UnixMilli()) / 1000
	for _, duration := range []int64{seconds - 1, seconds} {
		path := fmt.Sprintf("/v1/messages/message/renew?lease_until=%d&lease=%d", lease, duration)
		f.request("POST", path, http.StatusConflict)
		if row := f.row("message"); row.status != "claimed" || row.lease != lease {
			t.Errorf("claim changed after refused renewal: %+v", row)
		}
	}
}

func TestRenewRejectsLapsedQueuedAndDeliveredRows(t *testing.T) {
	f := newTriageInbox(t)
	for _, state := range []string{"claimed", "queued", "delivered"} {
		f.add(state, state, "alice", "p1", "", "", "")
		lease := f.now.Add(time.Second).UnixMilli()
		if state == "claimed" {
			lease = f.now.UnixMilli() // A lease at the boundary has already lapsed.
		}
		if _, err := f.raw.Exec("UPDATE messages SET status = ?, lease_until = ? WHERE id = ?", state, lease, state); err != nil {
			t.Fatal(err)
		}
		f.request("POST", fmt.Sprintf("/v1/messages/%s/renew?lease_until=%d", state, lease), http.StatusConflict)
		if r := f.row(state); r.status != state || r.lease != lease {
			t.Errorf("%s changed after refused renewal: %+v", state, r)
		}
	}
}

func TestRenewRequiresTheClaimRecipientsToken(t *testing.T) {
	f := newTriageInbox(t)
	f.add("only-bob", "t", "alice", "p1", "", "", "")
	msgs, _ := f.claim("", "only-bob")
	path := fmt.Sprintf("/v1/messages/only-bob/renew?lease_until=%d", msgs[0].LeaseUntil)
	for _, tc := range []struct {
		auth string
		want int
	}{{"", http.StatusUnauthorized}, {"Bearer alice-test", http.StatusConflict}} {
		req := httptest.NewRequest("POST", path, nil)
		req.Header.Set("Authorization", tc.auth)
		res := httptest.NewRecorder()
		f.api.ServeHTTP(res, req)
		if res.Code != tc.want {
			t.Errorf("renew returned %d %s, want %d", res.Code, res.Body, tc.want)
		}
	}
	if r := f.row("only-bob"); r.lease != msgs[0].LeaseUntil {
		t.Errorf("claim changed after refused renewal: %+v", r)
	}
}
