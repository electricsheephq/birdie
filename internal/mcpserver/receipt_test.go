package mcpserver

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"birdie/internal/bus"
)

func TestListSentShowsWhatThisSessionSentAndItsReceipt(t *testing.T) {
	srv, b, _ := holdBridge(t, nil)
	ctx := t.Context()
	if _, err := b.Send(ctx, "claude", bus.SendInput{FromSession: "other", To: "peer", Content: "another session's message"}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	srv.out = &output
	requestResult := func(method string, params any, result any) {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		output.Reset()
		srv.handle(ctx, request{ID: json.RawMessage("1"), Method: method, Params: raw})
		var response struct {
			Result json.RawMessage
			Error  *rpcError
		}
		if err := json.Unmarshal(output.Bytes(), &response); err != nil || response.Error != nil {
			t.Fatalf("%s: RPC error %v, decode error %v", method, response.Error, err)
		}
		if err := json.Unmarshal(response.Result, result); err != nil {
			t.Fatal(err)
		}
	}
	var listed struct{ Tools []struct{ Name string } }
	requestResult("tools/list", nil, &listed)
	if !slices.ContainsFunc(listed.Tools, func(tool struct{ Name string }) bool { return tool.Name == "list_sent" }) {
		t.Fatal("list_sent is missing from tools/list")
	}
	call := func(name string, args map[string]any, out any) {
		t.Helper()
		var tool struct {
			Content []struct{ Text string }
			IsError bool
		}
		requestResult("tools/call", map[string]any{"name": name, "arguments": args}, &tool)
		if tool.IsError || len(tool.Content) != 1 {
			t.Fatalf("%s failed: %+v", name, tool)
		}
		if err := json.Unmarshal([]byte(tool.Content[0].Text), out); err != nil {
			t.Fatal(err)
		}
	}
	var sent struct {
		MessageID string `json:"message_id"`
		ThreadID  string `json:"thread_id"`
		Receipt   string
	}
	call("send_message", map[string]any{"to": "peer", "content": "update\nmore detail", "kind": "fyi"}, &sent)
	if sent.MessageID == "" || sent.ThreadID == "" || sent.Receipt != "get_thread shows when it is delivered; don't wait for it." {
		t.Fatalf("send result = %+v", sent)
	}
	msgs, err := b.Receive(ctx, "peer", sent.ThreadID, 0)
	if err != nil || len(msgs) != 1 || msgs[0].ID != sent.MessageID {
		t.Fatalf("peer inbox = %+v, %v", msgs, err)
	}
	var thread, sentList struct{ Messages []bus.Message }
	call("get_thread", map[string]any{"thread_id": sent.ThreadID}, &thread)
	call("list_sent", map[string]any{"since_hours": 1, "limit": 10}, &sentList)
	for _, msgs := range [][]bus.Message{thread.Messages, sentList.Messages} {
		if len(msgs) != 1 || msgs[0].ID != sent.MessageID || msgs[0].Receipt == nil || msgs[0].Receipt.State != bus.StatusDelivered {
			t.Fatalf("wanted one delivered message from this session, got %+v", msgs)
		}
	}
	if sentList.Messages[0].Content != "update" || sentList.Messages[0].FromSession != srv.c.Session() || srv.c.Session() == "" {
		t.Fatalf("list_sent preview or session is wrong: %+v", sentList.Messages[0])
	}
	call("list_sent", map[string]any{"open_only": true}, &sentList)
	if len(sentList.Messages) != 0 {
		t.Fatalf("open_only returned %+v", sentList.Messages)
	}
}
