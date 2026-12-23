//go:build proof

package main

import (
	"encoding/json"
	"testing"
)

// Only a notice from birdie itself, about this message, that says it won't
// arrive counts as telling the sender.
func TestOnlyAFinalNoticeCountsAsTellingTheSender(t *testing.T) {
	frame := func(from, text string) string {
		b, _ := json.Marshal(map[string]any{"message": map[string]string{"content": `<birdie-message from="` + from + `" message_id="n">` + text}})
		return string(b) + "\n"
	}
	expired := "your message msg_a to claude expired. That session stopped"
	for name, c := range map[string]struct {
		screen string
		want   bool
	}{
		"expired":                      {frame("birdie", expired), true},
		"gave up":                      {frame("birdie", "Your message msg_a to hook could not be delivered after 8 attempts"), true},
		"held, so more news is coming": {frame("birdie", "your message msg_a to claude is held."), false},
		"about another message":        {frame("birdie", "your message msg_b to claude expired. x") + frame("birdie", "your message msg_a to claude is held."), false},
		"another agent says so":        {frame("claude", expired), false},
	} {
		if got := toldLater(decode([]byte(c.screen)), "msg_a"); got != c.want {
			t.Errorf("%s: told = %v, want %v", name, got, c.want)
		}
	}
}
