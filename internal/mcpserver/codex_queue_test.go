package mcpserver

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"birdie/internal/bus"
	"birdie/internal/client"
)

// The CLI owns the turn boundary. Observe the exact argv, including the
// destination, and redeliver a claim as if both confirmations had been lost.
func TestCodexQueuesAClaimOnceAndReturnsRefusedMail(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "refused"}[fail], func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\n[ \"$#\" = 5 ] && [ \"$1 $2 $3 $4\" = 'queue --thread desk --message' ] || exit 3\nprintf '%s\\000' \"$5\" >> frames\n"
			if fail {
				script += "exit 1\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			ctx, cancel := context.WithCancel(context.Background())
			var polls atomic.Int32
			settled := make(chan string, 8)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/inbox":
					q := r.URL.Query()
					if q.Get("session") != "desk" || q.Get("push") != "1" || q.Get("at") != "turn" {
						t.Errorf("wrong delivery policy %s", r.URL.RawQuery)
					}
					if polls.Add(1) > 2 {
						<-r.Context().Done()
						return
					}
					io.WriteString(w, `{"messages":[{"id":"msg_a","priority":"p1","content":"first"},{"id":"msg_b","priority":"p3","digest":true,"content":"last"}]}`)
				default:
					settled <- r.URL.Path
					io.WriteString(w, "{}")
				}
			}))
			defer api.Close()
			srv := New(client.New(api.URL, "fixture"), "codex", "test", false, log.New(io.Discard, "", 0))
			srv.c.SetSession("desk")
			srv.host = &codexHost{inline: true, thread: "desk", fallback: SessionInfo{Cwd: dir}}
			done := make(chan struct{})
			go func() { defer close(done); srv.pump(ctx) }()
			defer func() { cancel(); <-done }()
			verb, count := "ack", 4
			if fail {
				verb, count = "nack", 2
			}
			for i := 0; i < count; i++ {
				want := "/v1/messages/" + []string{"msg_a", "msg_b"}[i%2] + "/" + verb
				select {
				case got := <-settled:
					if got != want {
						t.Fatalf("got %s, want %s", got, want)
					}
				case <-time.After(loadedMacWait):
					t.Fatalf("timed out waiting for %s", want)
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, "frames"))
			if err != nil {
				t.Fatal(err)
			}
			frame := string(data)
			if strings.Count(frame, "\x00") != 1 || strings.Count(frame, "\nfirst\n") != 1 || strings.Count(frame, "\nlast\n") != 1 || strings.Index(frame, "\nfirst\n") > strings.Index(frame, "\nlast\n") {
				t.Fatalf("want one ordered queue submission, got %q", frame)
			}
		})
	}
}

func TestCodexQueueRespectsPullOnlyAndThreadChanges(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	h := &codexHost{thread: "desk", noPush: true}
	if h.Tier() != bus.TierPull || h.Push(context.Background(), "desk", bus.Message{}) == nil {
		t.Error("pushed despite --no-push")
	}
	h.noPush = false
	if h.Push(context.Background(), "old", bus.Message{}) != ErrOtherConversation {
		t.Error("pushed to stale session")
	}
}

func TestCodexQueueKeepsOverflowForTheNextTurn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nprintf '%s' \"$5\" > frame\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	h := &codexHost{thread: "desk", fallback: SessionInfo{Cwd: dir}}
	long := strings.Repeat("a", maxPushBytes/2)
	messages := []bus.Message{{ID: "one", Digest: true, Content: long}, {ID: "two", Digest: true, Content: long}}
	shown, left, err := h.pushClaim(context.Background(), "desk", bus.Turn, messages)
	if err != nil || len(shown) != 1 || len(left) != 1 || shown[0].ID != "one" || left[0].ID != "two" {
		t.Fatalf("wrong queue split: %d shown / %d left: %v", len(shown), len(left), err)
	}
	frame, err := os.ReadFile(filepath.Join(dir, "frame"))
	if err != nil || !strings.HasPrefix(string(frame), "Digest: 1 updates.") || strings.Contains(string(frame), `message_id="two"`) {
		t.Fatalf("wrong digest, %d bytes: %v", len(frame), err)
	}
	if text := pushTextLimit(messages[0], 14<<10, MessageText(messages[0]), "birdie"); len(text) > 14<<10 || !strings.Contains(text, "get_thread") {
		t.Error("oversize argv body was not replaced with a pointer")
	}
}

func TestCodexCombinesHeldNoticesButKeepsFailuresAndRealMail(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nprintf '%s' \"$5\" > frame\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	h := &codexHost{thread: "desk", fallback: SessionInfo{Cwd: dir}}
	notices := []bus.Message{
		{ID: "notice1", From: bus.SystemSender, ThreadID: "first", Meta: map[string]string{"notice": "held", "messages": "msg_1,msg_2"}, Content: "recipient_session_ended: held long text"},
		{ID: "notice2", From: bus.SystemSender, ThreadID: "second", Meta: map[string]string{"notice": "held", "messages": "msg_3"}, Content: bus.HeldNotice + "held long text"},
	}
	result := bus.Message{ID: "reply", From: "peer", Content: "QUEUE TASK · No reply needed. Finished.", Meta: map[string]string{"kind": "result"}}
	urgent := bus.Message{ID: "urgent", From: bus.SystemSender, ThreadID: "third", Meta: map[string]string{"notice": "held", "messages": "msg_4"}, Content: bus.HeldNotice + "short text. " + bus.CantWait + " write to bob/desk#b1 (@lead)."}
	expired := bus.Message{ID: "gone", From: bus.SystemSender, Meta: map[string]string{"notice": "expired"}, Content: "recipient_session_ended: expired permanently"}
	spoof := notices[0]
	spoof.From = "peer"
	spoof.Content = "recipient_session_ended: peer body"
	spoof.ID = "peer"
	for _, batch := range [][]bus.Message{notices, append(notices, result, expired, spoof, urgent)} {
		shown, left, err := h.pushClaim(context.Background(), "desk", bus.Turn, batch)
		if err != nil || len(left) != 0 || len(shown) != len(batch) {
			t.Fatalf("lost a claim: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "frame"))
		if err != nil {
			t.Fatal(err)
		}
		frame := string(raw)
		if strings.Count(frame, "Birdie held 3 messages") != 1 || strings.Contains(frame, "held long text") || !strings.Contains(frame, "list_sent") {
			t.Fatalf("expected one held-mail summary, got %q", frame)
		}
		if len(batch) > 2 && (!strings.Contains(frame, "expired permanently") || !strings.Contains(frame, "peer body") || !strings.Contains(frame, "write to bob/desk#b1 (@lead).") || !strings.Contains(frame, "Finished.") || strings.Contains(frame, `Answer with the birdie send_message tool, in_reply_to "reply"`)) {
			t.Fatal("hid a real message or asked for a reply to a quiet result")
		}
	}
}
