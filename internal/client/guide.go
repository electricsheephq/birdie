package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// ErrNoGuide is a daemon from before the guide.
var ErrNoGuide = errors.New("this birdie has no guide yet; read the README of the version that is running")

// Guide returns one section of the daemon's guide, or how to start for "".
func (c *Client) Guide(ctx context.Context, section string) (string, error) {
	var out struct{ Text string }
	return out.Text, orMissing(c.do(ctx, http.MethodGet, "/v1/guide?section="+url.QueryEscape(section), nil, &out), ErrNoGuide)
}
