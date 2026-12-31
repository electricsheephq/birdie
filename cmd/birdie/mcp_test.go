package main

import (
	"strings"
	"testing"
)

// birdie is the default server name, so --neutral-name alone can't work.
func TestNeutralNameSaysThatItNeedsAServerName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BIRDIE_TOKEN", "codex-tok")
	for _, args := range [][]string{{"--neutral-name"}, {"--neutral-name", "--server-name", "Shared Bus"}} {
		err := runMCP(t.Context(), append(args, "--as", "codex"))
		if err == nil || !strings.Contains(err.Error(), "--server-name shared_bus") {
			t.Fatalf("%q: %v", args, err)
		}
	}
}
