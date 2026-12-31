package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"birdie/internal/bus"
)

// ErrNoBoard is a daemon from before the board.
var ErrNoBoard = errors.New("this birdie has no board yet; it needs a newer daemon")

func (c *Client) board(ctx context.Context, method, path string, body, out any) error {
	return orMissing(c.do(ctx, method, path, body, out), ErrNoBoard)
}

// orMissing is missing if err comes from a daemon without the route, or else err.
func orMissing(err, missing error) error {
	var api *APIError
	// A route's own "not found" says what is missing. A daemon without the
	// route answers in plain text, which leaves only the status.
	if errors.As(err, &api) && api.Status == http.StatusNotFound && api.Message == fmt.Sprintf("%d %s", api.Status, http.StatusText(api.Status)) {
		return missing
	}
	return err
}

func (c *Client) Board(ctx context.Context, f bus.BoardFilter) (bus.BoardList, error) {
	q := url.Values{}
	for key, value := range map[string]string{"repo": f.Repo, "issue": f.Issue, "owner": f.Owner, "state": f.State} {
		if value != "" {
			q.Set(key, value)
		}
	}
	if f.All {
		q.Set("all", "1")
	}
	var out bus.BoardList
	return out, c.board(ctx, http.MethodGet, "/v1/board?"+q.Encode(), nil, &out)
}

func (c *Client) SearchBoard(ctx context.Context, query string) (bus.BoardSearch, error) {
	var out bus.BoardSearch
	return out, c.board(ctx, http.MethodGet, "/v1/board/search?q="+url.QueryEscape(query), nil, &out)
}

func (c *Client) JobCard(ctx context.Context, number int64, all bool) (bus.JobCard, error) {
	path := jobPath(number)
	if all {
		path += "?all=1"
	}
	var out bus.JobCard
	return out, c.board(ctx, http.MethodGet, path, nil, &out)
}

func (c *Client) Roles(ctx context.Context) ([]bus.Role, error) {
	var out struct{ Roles []bus.Role }
	return out.Roles, c.board(ctx, http.MethodGet, "/v1/roles", nil, &out)
}

func (c *Client) OpenJob(ctx context.Context, in bus.CardInput) (bus.BoardResult, error) {
	if in.Session == "" {
		in.Session = c.Session()
	}
	var out bus.BoardResult
	return out, c.board(ctx, http.MethodPost, "/v1/board", in, &out)
}

func (c *Client) SetJob(ctx context.Context, number int64, in bus.CardInput) (bus.BoardResult, error) {
	if in.Session == "" {
		in.Session = c.Session()
	}
	var out bus.BoardResult
	return out, c.board(ctx, http.MethodPost, jobPath(number), in, &out)
}

func (c *Client) PostToJob(ctx context.Context, number int64, in bus.PostInput) (bus.BoardResult, error) {
	if in.Session == "" {
		in.Session = c.Session()
	}
	var out bus.BoardResult
	return out, c.board(ctx, http.MethodPost, jobPath(number)+"/posts", in, &out)
}

func (c *Client) Decide(ctx context.Context, number int64, in bus.DecisionInput) (bus.BoardResult, error) {
	if in.Session == "" {
		in.Session = c.Session()
	}
	var out bus.BoardResult
	return out, c.board(ctx, http.MethodPost, jobPath(number)+"/decisions", in, &out)
}

func jobPath(number int64) string { return "/v1/board/" + strconv.FormatInt(number, 10) }
