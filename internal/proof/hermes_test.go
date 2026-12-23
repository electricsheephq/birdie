//go:build proof

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/httpapi"
	"birdie/internal/store"
)

// hermes runs part of hermes_proof.py against a bus of its own. PROOF_PYTHON
// is the command that starts a Python with hypothesis in it.
func hermes(t *testing.T, part string) {
	dir := t.TempDir()
	tokens := filepath.Join(dir, "home", "tokens")
	must(os.MkdirAll(tokens, 0o700))
	st, err := store.Open(filepath.Join(dir, "bus.db"))
	must(err)
	defer st.Close()
	for _, n := range []string{"hermes", "peer"} {
		must(st.CreateAgent(context.Background(), bus.Agent{Name: n, TokenHash: bus.HashToken(n + "-made-up"), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}))
		must(os.WriteFile(filepath.Join(tokens, n), []byte(n+"-made-up"), 0o600))
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bus.New(st, quiet)
	b.LoopLimit = -1
	var skew atomic.Int64
	b.Now = func() time.Time { return time.Now().Add(time.Duration(skew.Load()) * time.Second) }
	mux := http.NewServeMux()
	mux.Handle("/", httpapi.New(b, quiet))
	mux.HandleFunc("POST /test/clock", func(w http.ResponseWriter, r *http.Request) {
		s, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		must(err)
		skew.Store(s)
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	python := strings.Fields(os.Getenv("PROOF_PYTHON"))
	if len(python) == 0 {
		python = []string{"python3"}
	}
	script := "hermes_proof.py"
	if f := os.Getenv("PROOF_SCRIPT"); f != "" { // to run some of the plugin's own tests
		script, part = f, os.Getenv("PROOF_TESTS")
	}
	c := exec.Command(python[0], append(python[1:], "-W", "ignore::ResourceWarning", script, part)...)
	// No part of the caller's environment: a real token or home must not reach the plugin.
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "PROOF_DIR=" + dir, "PYTHONDONTWRITEBYTECODE=1",
		"UV_CACHE_DIR=" + os.Getenv("UV_CACHE_DIR"), "PLANT=" + os.Getenv("PLANT"), "PROOF_DEPTH=" + os.Getenv("PROOF_DEPTH"), "PROOF_PART=" + os.Getenv("PROOF_PART"), "PROOF_EXAMPLES=" + os.Getenv("PROOF_EXAMPLES"),
		"BIRDIE_TEST_URL=" + srv.URL, "BIRDIE_TEST_DB=" + filepath.Join(dir, "bus.db"),
		"BIRDIE_TEST_TOKEN_FILE=" + filepath.Join(tokens, "hermes"), "BIRDIE_TEST_PEER_TOKEN_FILE=" + filepath.Join(tokens, "peer")}
	if os.Getenv("PROOF_EXAMPLES") == "" {
		c.Env = append(c.Env, "PROOF_EXAMPLES=100")
	}
	out, err := c.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}

func TestHermesSequences(t *testing.T)   { hermes(t, "Search") }
func TestHermesKnownBreaks(t *testing.T) { hermes(t, "KnownBreaks") }
func TestHermesEveryOrder(t *testing.T)  { hermes(t, "EveryOrder") }
func TestHermesOldIssues(t *testing.T)   { hermes(t, "OldIssues") }
