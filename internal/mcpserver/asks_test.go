package mcpserver

import (
	"fmt"
	"strings"
	"testing"

	"birdie/internal/bus"
)

func TestADeliveryOfSeveralLettersNamesThoseThatAsk(t *testing.T) {
	letter := func(id, from, kind string, meta ...string) bus.Message {
		m := bus.Message{ID: id, From: from, Priority: "p1", Content: "text", Meta: map[string]string{"kind": kind}}
		for i := 0; i+1 < len(meta); i += 2 {
			m.Meta[meta[i]] = meta[i+1]
		}
		return m
	}
	frame := func(limit int, msgs ...bus.Message) []string {
		text := make([]string, len(msgs))
		for i, m := range msgs {
			text[i] = PushText(m)
		}
		return claimFrame(msgs, text, limit)
	}
	news, question := letter("msg_1", "alice", "result"), letter("msg_2", "carol", "question")
	wanted, dated := letter("msg_3", "carol", "fyi", "wanted", "a number"), letter("msg_4", "dave", "fyi", "proceed_at", "2030-05-06T12:00:00Z")
	decision := letter("msg_5", "eve", "decision") // perhaps the answer to one of the reader's own
	const limit = 1 << 20

	got := frame(limit, question, news, wanted, dated, decision)
	end := "</birdie-message>\n\n3 of these 5 letters ask you something, so answer each, even with a short no: msg_2 from carol, msg_3 from carol, msg_4 from dave."
	if all := strings.Join(got, frameSeparator); !strings.Contains(all, "3 of these 5 letters") || strings.Count(all, "of these") != 1 || !strings.HasSuffix(all, strings.TrimPrefix(end, "</birdie-message>")) {
		t.Errorf("five letters end with %q", all[max(0, len(all)-300):])
	}
	for name, msgs := range map[string][]bus.Message{"two letters": {question, wanted}, "no question": {news, news, decision, news},
		"birdie's own": {news, news, letter("msg_6", bus.SystemSender, "question")}} {
		if all := strings.Join(frame(limit, msgs...), frameSeparator); strings.Contains(all, "of these") {
			t.Errorf("%s: %s", name, all)
		}
	}

	var many []bus.Message
	for i := range 13 {
		many = append(many, letter(fmt.Sprintf("msg_%d", i), "carol", "question"))
	}
	if all := strings.Join(frame(limit, many...), frameSeparator); !strings.HasSuffix(all, "msg_9 from carol and 3 more.") || !strings.Contains(all, "13 of these 13") {
		t.Errorf("thirteen questions end with %q", all[len(all)-200:])
	}

	// What no longer fits isn't named, and the line counts towards the limit.
	size := len(strings.Join(frame(limit, question, news, wanted, dated), frameSeparator))
	for cut := size - 1; cut > size-len(asksLine([]bus.Message{question, news, wanted, dated})); cut -= 20 {
		got := frame(cut, question, news, wanted, dated)
		if all := strings.Join(got, frameSeparator); len(got) != 3 || len(all) > cut || !strings.Contains(all, "2 of these 3 letters") || strings.Contains(all, "msg_4") {
			t.Fatalf("limit %d of %d: %d letters in %d bytes", cut, size, len(got), len(all))
		}
	}
}
