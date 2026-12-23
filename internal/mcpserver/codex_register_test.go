package mcpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"birdie/internal/bus"
	"birdie/internal/client"
)

func TestCodexRegisterIsPrivateToCodex(t *testing.T) {
	s, _, _, out := bridge(t)
	for _, name := range []string{"claude", "codex", "grok", "other"} {
		s.host = DetectHost(name, HostOptions{})
		out.Reset()
		s.handle(t.Context(), request{Method: "tools/list", ID: json.RawMessage("1")})
		if bytes.Contains(out.Bytes(), []byte(`"register_session"`)) != (name == "codex") {
			t.Fatalf("wrong catalog for %s", name)
		}
	}
}

func TestCodexLifecycleRegistersOnceWithoutReadingMail(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	var reports atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/v1/sessions/desk" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return
		}
		var in bus.SessionInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Replaces != procID() || in.Tier != bus.TierPush {
			t.Errorf("bad registration: %+v %v", in, err)
		}
		if reports.Add(1) == 1 {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"pull_only":true}`)
	}))
	defer api.Close()
	c := client.New(api.URL, "fixture")
	c.SetSession(procID())
	s := New(c, "codex", "test", false, log.New(io.Discard, "", 0))
	h := DetectHost("codex", HostOptions{}).(*codexHost)
	s.host = h
	h.fallback.Cwd = dir
	call := func(params string) bool {
		t.Helper()
		var b bytes.Buffer
		s.out = &b
		s.handle(t.Context(), request{Method: "tools/call", ID: json.RawMessage("1"), Params: json.RawMessage(params)})
		return bytes.Contains(b.Bytes(), []byte(`"text":"{}"`)) && !bytes.Contains(b.Bytes(), []byte(`"isError":true`))
	}
	for _, params := range []string{
		`{"name":"register_session","arguments":{}}`,
		`{"name":"register_session","arguments":{"threadId":"other"},"_meta":{"threadId":"desk"}}`,
	} {
		if call(params) || c.Session() != procID() {
			t.Fatalf("accepted invalid call %s", params)
		}
	}
	const register = `{"name":"register_session","arguments":{},"_meta":{"threadId":"desk"}}`
	if call(register) {
		t.Fatal("reported success while offline")
	}
	for range 3 {
		if !call(register) {
			t.Fatal("registration failed")
		}
	}
	if call(`{"name":"register_session","arguments":{},"_meta":{"threadId":"other"}}`) {
		t.Fatal("a stale hook switched sessions")
	}
	if s.tier() != bus.TierPull || reports.Load() != 2 || c.Session() != "desk" {
		t.Fatalf("tier=%s reports=%d session=%s", s.tier(), reports.Load(), c.Session())
	}
}

func TestCodexHooksOnlyRegisterAndNeverSendPromptData(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "integrations", "codex", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	handler := map[string]any{"type": "mcp_tool", "server": "birdie", "tool": "register_session", "timeout": float64(2)}
	group := []any{map[string]any{"hooks": []any{handler}}}
	want := map[string]any{"hooks": map[string]any{"SessionStart": group, "UserPromptSubmit": group}}
	if !reflect.DeepEqual(config, want) {
		t.Fatalf("unexpected hooks: %s", data)
	}
}
