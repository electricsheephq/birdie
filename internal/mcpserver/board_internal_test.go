package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"birdie/internal/bus"
	"birdie/internal/client"
)

// The tool list is in every conversation's prompt, so the board's part of it
// stays small.
func TestTheBoardToolsStaySmall(t *testing.T) {
	size := 0
	var add func(v any)
	add = func(v any) {
		if s, ok := v.(schema); ok {
			for key, value := range s {
				if text, ok := value.(string); ok && key == "description" {
					size += utf8.RuneCountInString(text)
				}
				add(value)
			}
		}
	}
	for _, tool := range []schema{boardTool, boardPostTool} {
		before := size
		add(tool)
		raw, _ := json.Marshal(tool)
		t.Logf("%s: %d characters of description, %d bytes as JSON", tool["name"], size-before, len(raw))
	}
	if size < 1000 || size > 1600 { // fewer means that this no longer finds them
		t.Errorf("%d characters, want 1000 to 1600", size)
	}
}

func boardServer(t *testing.T, post http.HandlerFunc) *Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") })
	mux.HandleFunc("POST /v1/board/1/posts", post)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
	srv.host = &codexHost{noPush: true, fallback: procSession()}
	return srv
}

func (s *Server) boardPost(t *testing.T, args string) (text string, refused bool) {
	t.Helper()
	res, rerr := s.callTool(t.Context(), json.RawMessage(`{"name":"board_post","arguments":`+args+`,"_meta":{"threadId":"t1"}}`), new([]bus.Message), new(uint64))
	if rerr != nil {
		t.Fatal(rerr)
	}
	out := res.(map[string]any)
	return out["content"].([]map[string]string)[0]["text"], out["isError"] == true
}

func TestAPostWithoutAnAnswerFromBirdieMayHaveBeenMade(t *testing.T) {
	defer func(was time.Duration) { boardTimeout = was }(boardTimeout)
	boardTimeout = 100 * time.Millisecond
	for name, post := range map[string]http.HandlerFunc{
		"it stalls": func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		},
		"it breaks off": func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) },
	} {
		text, refused := boardServer(t, post).boardPost(t, `{"job":1,"text":"hello"}`)
		if !refused || !strings.HasPrefix(text, "The post may have been made, but birdie's answer didn't come: ") || !strings.HasSuffix(text, "Read the card with the board tool, and list_sent for any ring, before you try again.") {
			t.Errorf("%s: %q", name, text)
		}
	}
	text, _ := boardServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"no such role"}`)
	}).boardPost(t, `{"job":1,"text":"hello"}`)
	if !strings.HasPrefix(text, "no such role") {
		t.Errorf("a refusal is certain: %q", text)
	}
	srv := New(client.New("http://127.0.0.1:1", "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
	if _, err := srv.postToBoard(t.Context(), json.RawMessage(`{"job":1,"text":"hello"}`), "t1"); err == nil || strings.Contains(err.Error(), "may have been") {
		t.Errorf("no daemon took it: %v", err)
	}
}

func TestALostAnswerToOpeningAJobSaysToListTheBoard(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/board" {
			panic(http.ErrAbortHandler)
		}
		io.WriteString(w, "{}")
	}))
	defer api.Close()
	srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
	srv.host = &codexHost{noPush: true, fallback: procSession()}
	text, refused := srv.boardPost(t, `{"title":"Guide","done_when":"published","owner":"lead"}`)
	if !refused || !strings.HasPrefix(text, "The job may have been opened") || !strings.HasSuffix(text, "List the jobs with the board tool, and list_sent for any ring, before you try again.") {
		t.Errorf("%q", text)
	}
}

// One limit holds for all of a call: its write is reported though a read after
// it stalls, and a step that no time is left for wasn't done.
func TestTheTimeLimitCoversTheWholeCall(t *testing.T) {
	defer func(was time.Duration) { boardTimeout = was }(boardTimeout)
	boardTimeout = 300 * time.Millisecond
	stall := func(r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}
	const card, posted = `{"job":{"number":1},"post":{"text":"next: x"}}`, `{"job":{"number":1},"post":{"id":1}}`
	for _, c := range []struct {
		name, stalls, args, want string
		refused                  bool
	}{
		{"the unread count", "/v1/unread", `{"job":1,"text":"hello"}`, "\nposted on job 1;", false},
		{"the names for a decision", "/v1/agents", `{"job":1,"message_id":"msg_1"}`, "\nrecorded D1 on job 1;", false},
		{"the post after a card change", "/v1/board/1/posts", `{"job":1,"next":"x","text":"hello","message_id":"msg_1"}`, "\nchanged job 1: next: x\nThe post may have been made", true},
		{"the session report", "/v1/sessions/t1", `{"job":1,"text":"hello"}`, "no time was left for it", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case c.stalls:
					stall(r)
				case "/v1/board/1":
					io.WriteString(w, card)
				case "/v1/board/1/posts":
					io.WriteString(w, posted)
				case "/v1/board/1/decisions":
					io.WriteString(w, `{"job":{"number":1},"decision":{"number":1}}`)
				default:
					io.WriteString(w, "{}")
				}
			}))
			defer api.Close()
			srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
			srv.host = &codexHost{noPush: true, fallback: procSession()}
			srv.host.Observe(json.RawMessage(`{"threadId":"t1"}`))
			srv.c.SetSession("t1") // so the report is the board's own
			began := time.Now()
			text, refused := srv.boardPost(t, c.args)
			if refused != c.refused || !strings.Contains("\n"+text, c.want) {
				t.Errorf("refused = %v: %q", refused, text)
			}
			if took := time.Since(began); took > 3*boardTimeout {
				t.Errorf("it took %v", took)
			}
		})
	}
}

// A daemon from before questions stores the post and ignores both arguments.
func TestAnOlderDaemonThatIgnoresAskAndAnswersIsNamed(t *testing.T) {
	srv := boardServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"job":{"number":1},"post":{"id":1},"rings":[{"role":"docs","rang":true,"to":"bob/b1","message_id":"msg_1","note":"queued"}]}`)
	})
	const asks, answers = "This birdie is too old to ask: it rang as an ordinary tag, so expect no reply.", "This birdie is too old to send the post as an answer: reply to msg_9 directly."
	if text, _ := srv.boardPost(t, `{"job":1,"text":"@docs ready?","ask":true}`); !strings.Contains(text, asks) || strings.Contains(text, answers) {
		t.Errorf("ask: %q", text)
	}
	if text, _ := srv.boardPost(t, `{"job":1,"text":"@docs yes","answers":"msg_9"}`); !strings.Contains(text, answers) || strings.Contains(text, asks) {
		t.Errorf("answers: %q", text)
	}
	if text, _ := srv.boardPost(t, `{"job":1,"text":"@docs yes"}`); strings.Contains(text, "too old") {
		t.Errorf("a plain post: %q", text)
	}
}

func TestNothingIsPostedUnderAnUnknownConversation(t *testing.T) {
	wrote := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrote = wrote || strings.HasPrefix(r.URL.Path, "/v1/board")
		io.WriteString(w, "{}")
	}))
	defer api.Close()
	t.Setenv("CODEX_THREAD_ID", "")
	unsure := unsureHost{&refusingHost{pushed: make(chan string, 1)}, make(chan struct{}, 1)}
	unsure.id.Store("old")
	for name, c := range map[string]struct {
		host Host
		want string
	}{
		"a registry that can't be read":  {unsure, "Birdie can't tell which conversation this is right now"},
		"Codex before it names a thread": {&codexHost{fallback: procSession()}, "Waiting for Codex to identify this conversation."},
	} {
		srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
		srv.host = c.host
		res, rerr := srv.callTool(context.Background(), json.RawMessage(`{"name":"board_post","arguments":{"job":1,"text":"hello"}}`), new([]bus.Message), new(uint64))
		if rerr != nil {
			t.Fatal(rerr)
		}
		out := res.(map[string]any)
		if text := out["content"].([]map[string]string)[0]["text"]; out["isError"] != true || !strings.Contains(text, c.want) || wrote {
			t.Errorf("%s: %q, wrote = %v", name, text, wrote)
		}
	}
	// Codex names it with the call itself. Grok's can't change while it runs.
	t.Setenv("GROK_SESSION_ID", "")
	for name, host := range map[string]Host{"Codex": &codexHost{noPush: true, fallback: procSession()}, "Grok": &grokHost{fallback: procSession()}} {
		wrote = false
		srv := New(client.New(api.URL, "tok"), "alice", "test", false, log.New(io.Discard, "", 0))
		srv.host = host
		if _, rerr := srv.callTool(context.Background(), json.RawMessage(`{"name":"board_post","arguments":{"job":1,"text":"hello"},"_meta":{"threadId":"t1"}}`), new([]bus.Message), new(uint64)); rerr != nil || !wrote {
			t.Errorf("%s: nothing was written: %v", name, rerr)
		}
	}
}
