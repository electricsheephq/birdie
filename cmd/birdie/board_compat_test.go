package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"birdie/internal/bus"
)

// oldBirdie is a birdie built from before the board, to test against. CI has
// none, so these tests run by hand:
//
//	BIRDIE_OLD_BINARY=PATH go test ./cmd/birdie -run Older
func oldBirdie(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("BIRDIE_OLD_BINARY")
	if bin == "" {
		t.Skip("set BIRDIE_OLD_BINARY to a birdie built from before the board")
	}
	return bin
}

func TestAnOlderDaemonOpensTheDatabaseAgainAndLosesNothing(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	ctx := context.Background()
	for _, name := range []string{"alice", "bob"} {
		if out, err := m.command(old, nil, "agent", "add", name).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	var sent []string // every message, as thread and text
	send := func(text string) {
		t.Helper()
		got, err := m.client("alice", "a1").Send(ctx, bus.SendInput{To: "bob/b1", Content: text})
		if err != nil {
			t.Fatal(err)
		}
		sent = append(sent, got.ThreadID+" "+text)
	}
	check := func(when string) {
		t.Helper()
		alice := m.client("alice", "a1")
		for _, s := range sent {
			thread, text, _ := strings.Cut(s, " ")
			if msgs, err := alice.Thread(ctx, thread); err != nil || len(msgs) != 1 || msgs[0].Content != text {
				t.Errorf("%s: thread of %q = %+v, %v", when, text, msgs, err)
			}
		}
	}

	stop := m.serve(old)
	bob := m.client("bob", "b1")
	send("read before the upgrade")
	if got := m.inbox(bob); len(got) != 1 {
		t.Fatalf("bob got %+v", got)
	}
	send("waiting across the upgrade")
	if out, err := m.try([]string{"BIRDIE_NAME=alice"}, "board"); err == nil || !strings.Contains(out, "this birdie has no board yet") {
		t.Errorf("the older daemon's board: %v\n%s", err, out)
	}
	stop()

	stop = m.serve("")
	bob = m.client("bob", "b1")
	check("after the upgrade")
	if got := m.inbox(bob); len(got) != 1 || got[0].Content != "waiting across the upgrade" {
		t.Errorf("after the upgrade bob got %+v", got)
	}
	m.run(nil, "role", "set", "docs", "bob/b1")
	asAlice := []string{"BIRDIE_NAME=alice"}
	m.run(asAlice, "board", "open", "--session", "a1", "--title", "Guide", "--done-when", "published", "--owner", "docs")
	m.run(asAlice, "board", "decide", "1", "--session", "a1", "ship it")
	send("waiting across the downgrade")
	stop()

	stop = m.serve(old)
	bob = m.client("bob", "b1")
	check("after the downgrade")
	if got := m.inbox(bob); len(got) != 2 || !strings.Contains(got[0].Content, "Board job 1: Guide") || got[1].Content != "waiting across the downgrade" {
		t.Errorf("after the downgrade bob got %+v", got)
	}
	send("sent by the older daemon")
	if got := m.inbox(bob); len(got) != 1 {
		t.Errorf("mail doesn't flow in the older daemon: %+v", got)
	}
	stop()

	m.serve("")
	m.client("bob", "b1")
	check("after the second upgrade")
	wantText(t, m.run(asAlice, "board", "show", "1"), "Job 1: Guide", "D1", "ship it")
}

// oldBridge is an older `birdie mcp`, driven over its standard input and output.
type oldBridge struct {
	t   *testing.T
	in  io.Writer
	out *bufio.Reader
	id  int
}

func (m *machine) bridge(bin, agent string, env ...string) *oldBridge {
	m.t.Helper()
	cmd := m.command(bin, env, "mcp", "--as", agent)
	in, err := cmd.StdinPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() {
		in.Close()
		cmd.Process.Kill()
		cmd.Wait()
	})
	b := &oldBridge{t: m.t, in: in, out: bufio.NewReader(out)}
	b.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "test", "version": "1"}})
	fmt.Fprintln(b.in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return b
}

func (b *oldBridge) call(method string, params any) string {
	b.t.Helper()
	b.id++
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": b.id, "method": method, "params": params})
	if err != nil {
		b.t.Fatal(err)
	}
	fmt.Fprintln(b.in, string(raw))
	for {
		text, err := b.out.ReadString('\n')
		if err != nil {
			b.t.Fatalf("%s: the bridge stopped: %v", method, err)
		}
		var res struct{ ID int }
		if json.Unmarshal([]byte(text), &res); res.ID == b.id {
			return text
		}
	}
}

func (b *oldBridge) tool(name string, args map[string]any) string {
	b.t.Helper()
	return b.call("tools/call", map[string]any{"name": name, "arguments": args})
}

func TestAnOlderBridgeKeepsWorkingAcrossARestartOfTheNewDaemon(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	m.run(nil, "agent", "add", "alice")
	m.run(nil, "agent", "add", "bob")
	stop := m.serve("")
	alice, bob := m.bridge(old, "alice"), m.bridge(old, "bob")
	bob.tool("check_inbox", map[string]any{})

	send := func(n int) string {
		t.Helper()
		return alice.tool("send_message", map[string]any{"to": "bob", "content": fmt.Sprintf("letter-%02d", n), "kind": "fyi", "priority": "p1"})
	}
	var got []string
	collect := func() {
		t.Helper()
		res := bob.tool("check_inbox", map[string]any{})
		for i := range 10 {
			if text := fmt.Sprintf("letter-%02d", i); strings.Contains(res, text) {
				got = append(got, text)
			}
		}
	}
	if res := send(1); !strings.Contains(res, "msg_") {
		t.Fatal(res)
	}
	collect()
	send(2) // waits while the daemon is down
	stop()
	if res := send(3); strings.Contains(res, "msg_") {
		t.Errorf("a send to a stopped daemon reported success: %s", res)
	}
	m.serve("")
	send(4)
	for range 3 {
		collect()
		time.Sleep(200 * time.Millisecond)
	}
	if want := []string{"letter-01", "letter-02", "letter-04"}; !slices.Equal(got, want) {
		t.Errorf("bob got %v, want %v, each once", got, want)
	}

	// A board post reaches the older bridge as an ordinary message.
	agents, err := m.client("alice", "").Agents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agents {
		if a.Name == "bob" && len(a.Sessions) == 1 {
			m.run(nil, "role", "set", "docs", "bob/"+a.Sessions[0].ID)
		}
	}
	m.run([]string{"BIRDIE_NAME=alice"}, "board", "open", "--title", "Guide", "--done-when", "published", "--owner", "docs")
	if res := bob.tool("check_inbox", map[string]any{}); !strings.Contains(res, "Board job 1: Guide") {
		t.Errorf("bob's older bridge didn't get the ring: %s", res)
	}
}

func TestTheBoardToolsWorkWithAnOlderDaemon(t *testing.T) {
	old := oldBirdie(t)
	m := newMachine(t)
	for _, name := range []string{"alice", "bob"} {
		if out, err := m.command(old, nil, "agent", "add", name).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	m.serve(old)
	alice := m.bridge("", "alice")
	m.client("bob", "b1")
	if res := alice.tool("send_message", map[string]any{"to": "bob/b1", "content": "hello", "kind": "fyi"}); !strings.Contains(res, "msg_") {
		t.Errorf("a message through the older daemon: %s", res)
	}
	list := alice.tool("board", nil)
	if strings.Contains(list, "this birdie has no board yet") {
		wantText(t, alice.tool("board_post", map[string]any{"job": 1, "text": "hello"}), "this birdie has no board yet")
		return
	}
	// Built from after the board, but before the tools.
	if out, err := m.command(old, nil, "role", "set", "docs", "bob/b1").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantText(t, alice.tool("board_post", map[string]any{"title": "Guide", "done_when": "published", "owner": "docs", "text": "@docs please look"}), "opened job 1", "posted on job 1", "@docs: rang bob/b1")
	wantText(t, alice.tool("board", map[string]any{"job": 1}), "Job 1: Guide", "@docs please look")
	wantText(t, alice.tool("board_post", map[string]any{"job": 1, "text": "@docs ready?", "ask": true}), "@docs: rang bob/b1", "expect no reply")
	wantText(t, alice.tool("board_post", map[string]any{"job": 1, "text": "yes", "answers": "msg_9"}), "reply to msg_9 directly")
}
