package mcpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"birdie/internal/bus"
	"birdie/internal/client"
)

func TestSharedCodexWaitsForMetadataAndReportsOnlyTheNeutralName(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "inherited")
	var reports atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reports.Add(1)
		var in bus.SessionInput
		if r.Method != "PUT" || r.URL.Path != "/v1/sessions/01234567-89ab-7000-8000-012345678901" || json.NewDecoder(r.Body).Decode(&in) != nil ||
			in.Name != "codex-01234567-89ab" || in.Cwd != "" || in.Branch != "" || in.Replaces != "" {
			t.Errorf("unexpected shared request: %s %s %+v", r.Method, r.URL.Path, in)
		}
		io.WriteString(w, "{}")
	}))
	defer api.Close()
	s := New(client.New(api.URL, "fixture"), "codex", "test", false, log.New(io.Discard, "", 0))
	h := DetectHost("codex", HostOptions{NeutralName: true}).(*codexHost)
	h.fallback.Name = "private"
	s.host = h
	s.syncSession(t.Context(), h)
	if reports.Load() != 0 || h.Session().ID != "" || h.Tier() != bus.TierPull {
		t.Fatal("reported a process or inherited thread before registration")
	}
	var out bytes.Buffer
	s.out = &out
	call := func(params string) {
		out.Reset()
		s.handle(t.Context(), request{Method: "tools/call", ID: json.RawMessage("1"), Params: json.RawMessage(params)})
	}
	call(`{"name":"check_inbox","arguments":{}}`)
	if reports.Load() != 0 || !strings.Contains(out.String(), `"isError":true`) {
		t.Fatal("unbound inbox request")
	}
	for range 2 {
		call(`{"name":"register_session","arguments":{},"_meta":{"threadId":"01234567-89ab-7000-8000-012345678901"}}`)
		if !strings.Contains(out.String(), `"text":"{}"`) {
			t.Fatal(out.String())
		}
	}
	if reports.Load() != 1 {
		t.Fatalf("got %d reports", reports.Load())
	}
	s.syncSession(t.Context(), h)
	if reports.Load() != 2 {
		t.Fatal("heartbeat missing")
	}
}

func TestCodexReminderNamesOnlyItsOwnInbox(t *testing.T) {
	for _, name := range []string{"", "birdie", "shared_bus"} {
		h := DetectHost("codex", HostOptions{ServerName: name}).(*codexHost)
		got := h.notice()
		if name == "shared_bus" {
			if !strings.Contains(got, "shared_bus.check_inbox") || strings.Contains(got, "call Birdie check_inbox") {
				t.Fatal(got)
			}
		} else if got != codexNotice {
			t.Fatal(got)
		}
	}
}

func TestUnexpectedClientCantReportFoldersInNeutralMode(t *testing.T) {
	for _, name := range []string{"other", "claude", "grok"} {
		h := DetectHost(name, HostOptions{NeutralName: true})
		if info := h.Session(); info != (SessionInfo{}) || h.Tier() != bus.TierPull {
			t.Fatalf("%s: %+v", name, info)
		}
	}
}

func TestNeutralCodexIgnoresAmbientIdentityEvenWhenGivenAShortID(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "ambient")
	h := DetectHost("codex", HostOptions{NeutralName: true})
	h.Observe(json.RawMessage(`{"threadId":"abc"}`))
	if got := h.Session(); got != (SessionInfo{ID: "abc", Name: "codex-abc"}) {
		t.Fatalf("%+v", got)
	}
}
