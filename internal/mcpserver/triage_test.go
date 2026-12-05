package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

func (f *claudeInbox) addTriageMessage(t *testing.T, id, thread, priority, kind, state string) {
	t.Helper()
	m := bus.Message{ID: id, ThreadID: thread, From: "alice", To: "claude", ToSession: "desk",
		Priority: priority, Content: id, Status: bus.StatusQueued, CreatedAt: time.UnixMilli(f.now.Load()),
		Meta: map[string]string{"kind": kind, "state": state}}
	if err := f.st.InsertMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
}

func TestTriageClaudeSocketShowsOneHeaderAndNotesOutsideTheFrames(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	if err := f.st.SetAgentConfig(context.Background(), "claude", "triage", "on"); err != nil {
		t.Fatal(err)
	}
	f.addTriageMessage(t, "ready", "t", "p1", "", "")
	f.addTriageMessage(t, "first", "t", "p3", "status", "running")
	f.addTriageMessage(t, "lead", "t", "p3", "status", "running")
	f.addTriageMessage(t, "fyi", "t", "p3", "fyi", "")
	for i := range 9 {
		f.addTriageMessage(t, fmt.Sprintf("later-%d", i), "t", "p3", "fyi", "")
	}
	f.now.Add(bus.Coalesce.Milliseconds())
	poll.resume <- nil
	var want = []string{"ready", "fyi"}
	for i := range 9 {
		want = append(want, fmt.Sprintf("later-%d", i))
	}
	frame := f.frame(t, want...)
	if strings.Count(frame, "Digest: ") != 1 || !strings.Contains(frame, "Digest: 10 updates. Triage them: act only on what needs you; most need no reply.\n<birdie-message") ||
		!strings.Contains(frame, "</birdie-message>\n+2 more on this thread (read them with get_thread).") ||
		!strings.Contains(frame, "</birdie-message>\nFor information: reply only if it needs something from you.") {
		t.Fatalf("triage socket frame: %s", frame)
	}
	f.poll(t, "boundary")
	f.statusIs(t, "first", bus.StatusDelivered)
	f.statusIs(t, "lead", bus.StatusDelivered)
}

func TestThePushDigestWithADeadlineOmitsTheNoReplyClause(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	if err := f.st.SetAgentConfig(t.Context(), "claude", "triage", "on"); err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(f.now.Load())
	m := bus.Message{ID: "deadline", ThreadID: "t", From: "alice", To: "claude", ToSession: "desk",
		Priority: "p1", Content: "deadline", Status: bus.StatusQueued, CreatedAt: now,
		Meta: map[string]string{"proceed_at": now.Add(time.Hour).Format(time.RFC3339)}}
	if err := f.st.InsertMessage(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	f.addTriageMessage(t, "fyi", "t", "p3", "fyi", "")
	f.now.Add(bus.Coalesce.Milliseconds())
	poll.resume <- nil
	frame := f.frame(t, "deadline", "fyi")
	// Red check: always add the no-reply clause, ignoring the deadline in the batch.
	if want := "Digest: 1 updates. Triage them: act only on what needs you.\n"; !strings.Contains(frame, want) {
		t.Fatalf("digest header missing %q in %s", want, frame)
	}
}

func TestTriageClaudeSocketShowsTheTrailAndFoldAfterTheTag(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	if err := f.st.SetAgentConfig(context.Background(), "claude", "triage", "on"); err != nil {
		t.Fatal(err)
	}
	f.addTriageMessage(t, "ready", "t", "p1", "", "")
	f.addTriageMessage(t, "first", "t", "p3", "status", "running")
	f.addTriageMessage(t, "lead", "t", "p3", "status", "running")
	f.now.Add(bus.Coalesce.Milliseconds())
	poll.resume <- nil
	frame := f.frame(t, "ready", "lead")
	if !strings.Contains(frame, "kind=\"status\" state=\"running\">\nlead\n</birdie-message>\n"+
		"Status trail on this thread: running x2\n1 earlier status messages in the same state are folded into this one.\n"+
		"For information: reply only if it needs something from you.") {
		t.Fatalf("triage socket frame: %s", frame)
	}
}

func TestTriageWaitForReplyKeepsTheClaimAnnotationsInJSON(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	if err := f.st.SetAgentConfig(context.Background(), "claude", "triage", "on"); err != nil {
		t.Fatal(err)
	}
	f.addTriageMessage(t, "ready", "t", "p1", "", "")
	for i := range 11 {
		f.addTriageMessage(t, fmt.Sprintf("fyi-%d", i), "t", "p3", "fyi", "")
	}
	// A ready row releases a digest on other threads too.
	for i := range 3 {
		f.addTriageMessage(t, fmt.Sprintf("running-%d", i), "other", "p3", "status", "running")
	}
	f.now.Add(bus.Coalesce.Milliseconds())
	claimed, resume := make(chan struct{}), make(chan struct{})
	poll.resume <- func() { close(claimed); <-resume }
	t.Cleanup(func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	})
	select {
	case <-claimed:
	case <-time.After(loadedMacWait):
		t.Fatal("the socket poll did not claim its batch")
	}

	type answer struct {
		reply any
		err   *rpcError
	}
	wait := func(thread string) <-chan answer {
		out := make(chan answer, 1)
		go func() {
			args := json.RawMessage(fmt.Sprintf(`{"name":"wait_for_reply","arguments":{"thread_id":%q,"timeout_seconds":25}}`, thread))
			var took []bus.Message
			conv := f.srv.convNow()
			reply, err := f.srv.callTool(context.Background(), args, &took, &conv)
			out <- answer{reply, err}
		}()
		deadline := time.Now().Add(loadedMacWait)
		for time.Now().Before(deadline) {
			f.srv.waitMu.Lock()
			waiting := len(f.srv.waiters[thread]) > 0
			f.srv.waitMu.Unlock()
			if waiting {
				return out
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("no waiter on %s", thread)
		return out
	}
	ready, status := wait("t"), wait("other")
	close(resume)

	assertFields := func(out <-chan answer, fields ...string) {
		t.Helper()
		select {
		case got := <-out:
			if got.err != nil {
				t.Fatal(got.err)
			}
			result := got.reply.(map[string]any)["content"].([]map[string]string)[0]["text"]
			for _, field := range fields {
				if !strings.Contains(result, field) {
					t.Errorf("wait_for_reply missing %s in %s", field, result)
				}
			}
		case <-time.After(loadedMacWait):
			t.Fatal("no reply to waiter")
		}
	}
	assertFields(ready, `"id": "ready"`, `"more": 1`)
	assertFields(status, `"id": "running-2"`, `"trail": "running x3"`, `"folded": 2`)
}

func TestTriageInformationFooterNeverReplacesTheQuestionInstruction(t *testing.T) {
	m := bus.Message{ID: "q", ThreadID: "t", From: "alice", Content: bus.ClarifyMarker + " 1. which branch?",
		Priority: "p3", Digest: true, Meta: map[string]string{"kind": "fyi"}}
	text := MessageText(m)
	if strings.Contains(text, "For information:") || !strings.Contains(text, "asks you questions") {
		t.Fatalf("question tagged fyi in a digest = %q", text)
	}
}

// An oversized p3 question is claimed as a pointer; the pointer keeps the question marker, so it is never framed as
// information (#86).
func TestTriageOversizedQuestionKeepsItsMarkerInThePointer(t *testing.T) {
	f := newClaudeInbox(t, "idle")
	poll := f.poll(t, "boundary")
	if err := f.st.SetAgentConfig(context.Background(), "claude", "triage", "on"); err != nil {
		t.Fatal(err)
	}
	f.addTriageMessage(t, "ready", "t", "p1", "", "")
	big := bus.Message{ID: "big", ThreadID: "t", From: "alice", To: "claude", ToSession: "desk", Priority: "p3",
		Content: " \u00a0\u3000" + bus.ClarifyMarker + " 1. which branch?\n" + strings.Repeat("x", bus.MaxDigestBytes+1),
		Status:  bus.StatusQueued, CreatedAt: time.UnixMilli(f.now.Load()), Meta: map[string]string{"kind": "fyi"}}
	if err := f.st.InsertMessage(context.Background(), big); err != nil {
		t.Fatal(err)
	}
	f.now.Add(bus.Coalesce.Milliseconds())
	poll.resume <- nil
	frame := f.frame(t, "ready", "big")
	if strings.Contains(frame, "For information:") || !strings.Contains(frame, "This message is too long to show here") {
		t.Fatalf("oversized question frame: %s", frame)
	}
}
