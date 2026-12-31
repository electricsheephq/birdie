package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// guideCmd prints the running daemon's guide, not one that this program holds:
// the two can be of different versions.
func guideCmd(ctx context.Context, args []string, w io.Writer) error {
	c, _, pos, err := boardClient(flag.NewFlagSet("guide", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("usage: birdie guide [SECTION]")
	}
	text, err := c.Guide(ctx, strings.Join(pos, ""))
	if err != nil {
		return err
	}
	fmt.Fprintln(w, text)
	return nil
}
