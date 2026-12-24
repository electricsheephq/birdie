package show

import (
	"testing"

	"birdie/internal/bus"
)

func TestAWordFromTheUserIsNotShownAsYou(t *testing.T) {
	b := Board{Sessions: SessionNames([]bus.Agent{{Name: "me"}, {Name: "claude"}})}
	if got := b.writer(bus.Writer{Agent: "me"}); got != "the user (me)" {
		t.Errorf("the user is shown as %q", got)
	}
	if got := b.writer(bus.Writer{Agent: "claude"}); got != "claude" {
		t.Errorf("claude is shown as %q", got)
	}
}
