//go:build darwin || linux

package mcpserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"birdie/internal/bus"
)

type codexAnswer struct {
	Messages []toolMessage
	Waiting  string
	Older    string
}

// page makes a tool call for mail and checks that Codex can show its answer whole.
func (c *codexChat) page(params string) codexAnswer {
	c.t.Helper()
	text, isErr := c.call(c.s, params)
	if isErr {
		c.t.Fatal(text)
	}
	if len(text) > codexPage {
		c.t.Fatalf("an answer of %d bytes, over the page of %d", len(text), codexPage)
	}
	if text, _, notice := strings.Cut(text, "\n\n("); notice {
		var a codexAnswer
		if err := json.Unmarshal([]byte(text), &a); err != nil {
			c.t.Fatal(err)
		}
		return a
	}
	var a codexAnswer
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		c.t.Fatal(err)
	}
	return a
}

// dense is n bytes that no tokenizer can pack, between two markers.
func dense(name string, n int) string {
	r := rand.New(rand.NewPCG(1, uint64(n)))
	var b strings.Builder
	b.WriteString("[" + name + " starts]")
	for b.Len() < n-len(name)-7 {
		b.WriteByte("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+/=.,;:-_"[r.IntN(71)])
	}
	b.WriteString("[" + name + " ends]")
	return b.String()
}

func readOn(thread, id string, offset int) string {
	return fmt.Sprintf(`{"name":"get_thread","arguments":{"thread_id":%q,"message_id":%q,"offset":%d}}`, thread, id, offset)
}

// The reproduction of #147, on a real store.
func TestTenLongMessagesReachCodexWholeOverSeveralReads(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	c.listing()
	var sent []bus.Message
	for i := range 10 {
		sent = append(sent, c.send("p1", dense(fmt.Sprintf("m%d", i), 8204)))
	}
	seen := ""
	var returned []string
	for reads := 0; len(returned) < len(sent); reads++ {
		if reads == 10 {
			t.Fatal("too many reads")
		}
		a := c.page(readInbox)
		for _, m := range a.Messages {
			returned = append(returned, m.ID)
			seen += m.Content
		}
		for i, m := range sent {
			if i < len(returned) {
				if returned[i] != m.ID {
					t.Fatal("not in the bus's order")
				}
				c.want(m, bus.StatusDelivered)
			} else {
				c.want(m, bus.StatusQueued)
			}
			if got, err := c.st.GetMessage(t.Context(), m.ID); err != nil || got.Attempts != 0 {
				t.Fatalf("giving mail back cost %d attempts (%v)", got.Attempts, err)
			}
		}
		left := len(sent) - len(returned)
		if left > 0 && (!strings.Contains(a.Waiting, fmt.Sprintf("%d more", left)) || !strings.Contains(a.Waiting, "check_inbox")) || left == 0 && a.Waiting != "" {
			t.Fatalf("%d left, but the answer says %q", left, a.Waiting)
		}
	}
	for i := range sent {
		if !strings.Contains(seen, fmt.Sprintf("[m%d starts]", i)) || !strings.Contains(seen, fmt.Sprintf("[m%d ends]", i)) {
			t.Fatalf("a marker of message %d is missing", i)
		}
	}
	notices, err := c.b.Receive(t.Context(), "peer", "", 0)
	if err != nil || len(notices) != 0 {
		t.Fatalf("the sender was told: %v %v", notices, err)
	}
}

// The rest of a page is said to hold a p0, wherever the bus put it.
func TestAPageSaysThatAP0IsWaiting(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	for i, prio := range []string{"p1", "p0", "p1", "p0"} {
		c.send(prio, dense(fmt.Sprint("m", i), 8000))
	}
	left := map[string]int{"p0": 2, "p1": 2}
	for n := 3; n >= 0; n-- {
		a := c.page(readInbox)
		if len(a.Messages) != 1 {
			t.Fatalf("%d messages", len(a.Messages))
		}
		left[a.Messages[0].Priority]--
		want := fmt.Sprintf("%d more waiting", n)
		if left["p0"] > 0 {
			want += fmt.Sprintf(" (%d of them p0)", left["p0"])
		}
		if n > 0 && !strings.Contains(a.Waiting, want+", not") {
			t.Fatalf("want %q, got %q", want, a.Waiting)
		}
	}
}

func TestShortMessagesShareAPage(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	for i := range 5 {
		c.send("p1", fmt.Sprint("short ", i))
	}
	if a := c.page(readInbox); len(a.Messages) != 5 || a.Waiting != "" {
		t.Fatalf("%d messages, %q", len(a.Messages), a.Waiting)
	}
}

func TestAMessageLongerThanAPageCanBeReadToItsEnd(t *testing.T) {
	long := map[string]string{
		"dense":   dense("big", 60_000),
		"escapes": strings.Repeat("<a href=\"x\">\\n\n", 60_000/14),
		"runes":   strings.Repeat("€漢🐦é", 60_000/12),
	}
	for name, content := range long {
		for _, server := range []string{"", "shared_bus"} {
			t.Run(name+server, func(t *testing.T) {
				c := newCodexChat(t, HostOptions{ServerName: server})
				m, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: content, Meta: map[string]string{"context": dense("context", 9000)}})
				if err != nil {
					t.Fatal(err)
				}
				next := c.send("p1", "short")
				a := c.page(readInbox)
				if len(a.Messages) != 1 || a.Messages[0].ID != m.ID || !strings.Contains(a.Waiting, "1 more") {
					t.Fatalf("%d messages, %q", len(a.Messages), a.Waiting)
				}
				part := a.Messages[0]
				tool := "with the birdie get_thread tool"
				if server != "" {
					tool = "with the shared_bus get_thread tool"
				}
				if len(part.Content) < 1000 || !strings.Contains(part.Pointer, tool) || !strings.Contains(part.Pointer, m.ThreadID) || !strings.Contains(part.Pointer, m.ID) {
					t.Fatalf("%d bytes and pointer %q", len(part.Content), part.Pointer)
				}
				c.want(m, bus.StatusDelivered)
				c.want(next, bus.StatusQueued)
				whole := part.Content
				for reads := 0; len(whole) < part.ContentBytes; reads++ {
					if reads == 60 {
						t.Fatal("no end")
					}
					got := c.page(readOn(m.ThreadID, m.ID, len(whole))).Messages[0]
					if got.Content == "" || !utf8.ValidString(got.Content) {
						t.Fatal("no progress, or a broken character")
					}
					whole += got.Content
				}
				if !strings.HasPrefix(whole, content) || !strings.Contains(whole[len(content):], "[context ends]") {
					t.Fatal("the parts don't add up to the message")
				}
			})
		}
	}
}

// A long p3 can arrive as a note that stands for its body. Offsets into the
// note, with a long context behind it, mean nothing in the body.
func TestACutNoteForALongBodyIsReadFromTheStart(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	reply := map[string]any{}
	c.h.cutMessage(reply, bus.Message{ID: "msg_long", ThreadID: "thr_long", From: "peer", Content: "(70000 bytes; read it in the thread)", ContentBytes: 70000,
		Meta: map[string]string{"context": dense("context", 12000)}}, 0, true)
	raw, _ := json.Marshal(reply)
	var a struct {
		Messages []struct {
			Bytes   int    `json:"content_bytes"`
			Pointer string `json:"pointer"`
		}
	}
	if err := json.Unmarshal(raw, &a); err != nil || len(a.Messages) != 1 {
		t.Fatal(err, string(raw))
	}
	if m := a.Messages[0]; m.Bytes != 70000 || !strings.HasSuffix(m.Pointer, "offset 0.") || strings.Contains(m.Pointer, "Bytes 0 to") {
		t.Fatalf("%d bytes, pointer %q", m.Bytes, m.Pointer)
	}
}

func TestWaitForReplyFillsAPageAndConfirmsOnlyThat(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	first := c.send("p1", dense("one", 8000))
	second, err := c.b.Send(t.Context(), "peer", bus.SendInput{ThreadID: first.ThreadID, To: "codex/desk", Content: dense("two", 8000)})
	if err != nil {
		t.Fatal(err)
	}
	wait := fmt.Sprintf(`{"name":"wait_for_reply","arguments":{"thread_id":%q,"timeout_seconds":5}}`, first.ThreadID)
	a := c.page(wait)
	if len(a.Messages) != 1 || a.Messages[0].ID != first.ID || !strings.Contains(a.Waiting, "1 more") || !strings.Contains(a.Waiting, "wait_for_reply") {
		t.Fatalf("%d messages, %q", len(a.Messages), a.Waiting)
	}
	c.want(first, bus.StatusDelivered)
	c.want(second, bus.StatusQueued)
	if a = c.page(wait); len(a.Messages) != 1 || a.Messages[0].ID != second.ID || a.Waiting != "" {
		t.Fatalf("%d messages, %q", len(a.Messages), a.Waiting)
	}
	c.want(second, bus.StatusDelivered)
}

// What the pump pushed is confirmed already. If it doesn't fit, it isn't given
// back, and the next wait returns it.
func TestWaitForReplyKeepsPushedMailThatDoesntFit(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	for _, id := range []string{"msg_a", "msg_b"} {
		c.s.remember(bus.Message{ID: id, ThreadID: "thr", Content: dense(id, 8000)}, c.s.convNow())
	}
	for _, id := range []string{"msg_a", "msg_b"} {
		if a := c.page(`{"name":"wait_for_reply","arguments":{"thread_id":"thr","timeout_seconds":5}}`); len(a.Messages) != 1 || a.Messages[0].ID != id {
			t.Fatalf("want %s, got %+v", id, a.Messages)
		}
	}
	if c.nacks.Load() != 0 {
		t.Fatal("gave back what it hadn't claimed")
	}
}

func TestGetThreadShowsCodexTheNewestAndHowToReadBack(t *testing.T) {
	c := newCodexChat(t, HostOptions{NoPush: true}) // its answers also carry the unread notice
	first := c.send("p1", dense("m0", 3000))
	ids := []string{first.ID}
	for i := 1; i < 9; i++ {
		m, err := c.b.Send(t.Context(), "peer", bus.SendInput{ThreadID: first.ThreadID, To: "codex/desk", Content: dense(fmt.Sprint("m", i), 3000)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	args := fmt.Sprintf(`"thread_id":%q`, first.ThreadID)
	left, before := len(ids), ""
	for left > 0 {
		a := c.page(`{"name":"get_thread","arguments":{` + args + before + `}}`)
		var got []string
		for _, m := range a.Messages {
			got = append(got, m.ID)
		}
		if len(got) == 0 || !slices.Equal(got, ids[left-len(got):left]) {
			t.Fatalf("got %v of the %d left", got, left)
		}
		left -= len(got)
		if left > 0 && (!strings.HasPrefix(a.Older, fmt.Sprintf("%d older", left)) || !strings.Contains(a.Older, got[0])) || left == 0 && a.Older != "" {
			t.Fatalf("%d left, but the answer says %q", left, a.Older)
		}
		before = fmt.Sprintf(`,"before":%q`, got[0])
	}
	for _, bad := range []string{`,"before":"msg_none"`, `,"message_id":"msg_none"`, before} {
		if text, isErr := c.call(c.s, `{"name":"get_thread","arguments":{`+args+bad+`}}`); !isErr {
			t.Fatalf("%s: %s", bad, text)
		}
	}
}

// After a page with a rest, both pages are due for the next reminder, alone and
// with a second inbox (#164).
func TestAPageWithARestIsFollowedByTheNextReminder(t *testing.T) {
	t.Run("one inbox", func(t *testing.T) {
		c := newCodexChat(t, HostOptions{})
		c.listing()
		c.send("p1", dense("one", 8000))
		rest := c.send("p1", dense("two", 8000))
		c.poll()
		c.page(readInbox)
		c.poll()
		if got := c.frames(); len(got) != 2 {
			t.Fatalf("%d reminders, want one for each page", len(got))
		}
		c.want(rest, bus.StatusQueued)
		c.page(readInbox)
		c.poll()
		c.want(rest, bus.StatusDelivered)
		if got := c.frames(); len(got) != 2 {
			t.Fatal("a reminder for an empty inbox")
		}
	})
	t.Run("two inboxes", func(t *testing.T) {
		t.Setenv("BIRDIE_CODEX_PAIR", "second")
		c := newCodexChat(t, HostOptions{})
		c.stub(strings.Replace(codexStub, "  IFS= read -r list\n", "  IFS= read -r list\n  printf '{\"id\":20,\"result\":{\"data\":[{\"id\":\"a\",\"status\":\"completed\",\"startedAt\":2500000000}]}}\\n'\n  IFS= read -r list\n", 1))
		c.listing()
		c.s.syncSession(t.Context(), c.h)
		other, second := c.bridge(HostOptions{ServerName: "second"})
		if c.h.pair == nil || second.pair == nil {
			t.Fatal("not paired")
		}
		other.c.SetSession("desk")
		c.send("p1", dense("one", 8000))
		rest := c.send("p1", dense("two", 8000))
		round := func(s *Server, h *codexHost, due bool) {
			t.Helper()
			if due {
				h.pair.wait.next = h.pair.started
			}
			if !s.pairReminder(t.Context(), h, "desk", s.convNow()) {
				t.Fatal("unexpected fallback")
			}
		}
		joint := func(want int) {
			t.Helper()
			c.poll()
			round(other, second, false)
			c.h.pair.wait.next = c.h.pair.started
			c.poll()
			round(other, second, true)
			got := c.frames()
			if len(got) != want || got[want-1] != c.h.pair.notice() {
				t.Fatalf("want joint reminder %d, got %q", want, got)
			}
			if c.h.pending != "desk" || second.pending != "desk" {
				t.Fatal("a side doesn't know that it is reminded")
			}
		}
		joint(1)
		if a := c.page(readInbox); a.Waiting == "" {
			t.Fatal("no rest")
		}
		second.pending = "" // the other inbox was read whole, and has new mail
		joint(2)
		c.want(rest, bus.StatusQueued)
	})
}

// One side's failure must not split the joint reminder in two.
func TestAPausedSideStaysInTheJointReminder(t *testing.T) {
	t.Setenv("BIRDIE_CODEX_PAIR", "second")
	c := newCodexChat(t, HostOptions{})
	c.listing()
	c.send("p1", "result")
	c.poll()
	c.h.failed()
	since := c.h.pair.wait.since
	c.h.pair.wait.next = since // due, but for the pause
	old := int64(0)
	for range 3 {
		c.poll()
		f, hints, err := c.h.pair.open("desk")
		if f == nil {
			t.Fatal(err)
		}
		f.Close()
		if hint := hints[0]; hint.Since != since.UnixNano() || hint.Seen <= old {
			t.Fatalf("its hint went stale: %+v", hint)
		}
		old = hints[0].Seen
	}
	if c.processes() != 0 {
		t.Fatal("codex was started during the pause")
	}
}

// Other hosts have no such limit: they get the same mail whole, as before.
func TestOtherHostsGetLongMailAndThreadsWhole(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	t.Setenv("CLAUDE_CONFIG_DIR", c.dir)
	t.Setenv("GROK_HOME", c.dir)
	for _, name := range []string{"claude", "grok", "cursor"} {
		var sent []bus.Message
		for i := range 3 {
			sent = append(sent, c.send("p1", dense(fmt.Sprint("m", i), 60_000)))
		}
		s, _ := c.bridge(HostOptions{})
		s.host = DetectHost(name, HostOptions{NoPush: true})
		s.host = pinnedHost{s.host}
		s.c.SetSession("desk")
		text, isErr := c.call(s, readInbox)
		var got struct{ Messages []json.RawMessage }
		if err := json.Unmarshal([]byte(text), &got); isErr || err != nil || len(got.Messages) != 3 {
			t.Fatalf("%s got %d messages: %v", name, len(got.Messages), err)
		}
		for i, m := range sent {
			c.want(m, bus.StatusDelivered)
			if !strings.Contains(string(got.Messages[i]), m.Content) {
				t.Fatalf("%s got message %d cut", name, i)
			}
		}
		for _, extra := range []string{`"waiting"`, `"pointer"`, `"older"`, `"content_bytes"`} {
			if strings.Contains(text, extra) {
				t.Fatalf("%s got %s", name, extra)
			}
		}
		// The arguments for reading on are Codex's only.
		text, _ = c.call(s, readOn(sent[0].ThreadID, sent[0].ID, 5))
		if !strings.Contains(text, sent[0].Content) {
			t.Fatalf("%s: get_thread is cut", name)
		}
	}
	for _, tool := range tools {
		if props := tool["inputSchema"].(schema)["properties"].(schema); tool["name"] == "get_thread" && len(props) != 1 {
			t.Fatal("Codex's arguments are in everyone's catalog")
		}
	}
	for _, tool := range codexTools() {
		if props := tool["inputSchema"].(schema)["properties"].(schema); tool["name"] == "get_thread" && len(props) != 4 {
			t.Fatal("Codex can't read on")
		}
	}
}

// pinnedHost acts for chat desk.
type pinnedHost struct{ Host }

func (pinnedHost) Session() SessionInfo { return SessionInfo{ID: "desk"} }

// Any HTTP sender can add metadata. Much of it, each value short, must not
// leave a page without room for the text.
func TestShortMetadataThatFillsAPageIsReadOnWithTheText(t *testing.T) {
	for name, content := range map[string]string{"long": dense("big", 30_000), "short": "a short text"} {
		t.Run(name, func(t *testing.T) {
			c := newCodexChat(t, HostOptions{})
			want := map[string]string{}
			for i := range 60 {
				want[fmt.Sprintf("key%02d", i)] = dense(fmt.Sprint("v", i), 200)
			}
			want["escaped"] = strings.Repeat("\x01", 200) // six times as long in JSON
			want[strings.Repeat("k", 12_000)] = "a long key"
			m, err := c.b.Send(t.Context(), "peer", bus.SendInput{To: "codex/desk", Content: content, Priority: "p1", Meta: want})
			if err != nil {
				t.Fatal(err)
			}
			c.advance(bus.Coalesce + time.Second)
			part := c.page(readInbox).Messages[0]
			c.want(m, bus.StatusDelivered)
			whole, kept := part.Content, part.Meta
			for reads := 0; part.Pointer != ""; reads++ {
				if reads == 30 {
					t.Fatal("no end")
				}
				part = c.page(readOn(m.ThreadID, m.ID, len(whole))).Messages[0]
				if part.Content == "" {
					t.Fatal("no progress")
				}
				if !maps.Equal(part.Meta, kept) {
					t.Fatal("the pages don't agree on what joined the text")
				}
				whole += part.Content
			}
			if !strings.HasPrefix(whole, content) {
				t.Fatal("the parts don't add up to the message")
			}
			for k, v := range want {
				in := kept[k]
				if joined := strings.Contains(whole, k+":\n"+v); joined == (in == v) {
					t.Fatalf("%.20s: in the text %v, in the metadata %v", k, joined, in == v)
				}
			}
		})
	}
}

func TestAnOffsetInsideACharacterStartsWithThatCharacter(t *testing.T) {
	c := newCodexChat(t, HostOptions{})
	m := c.send("p1", "🐦"+strings.Repeat("a", 15_000)+"é")
	for offset, want := range map[int]string{0: "🐦", 1: "🐦", 3: "🐦", 4: "a", 15_004: "é", 15_005: "é", 15_006: "", 20_000: ""} {
		got := c.page(readOn(m.ThreadID, m.ID, offset)).Messages[0].Content
		if !strings.HasPrefix(got, want) || want == "" && got != "" || strings.ContainsRune(got, utf8.RuneError) {
			t.Fatalf("offset %d starts with %.12q, want %q", offset, got, want)
		}
	}
}
