package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Log shipping helpers: list SimplePanel's containers (running or not) and
// follow a container's log stream for as long as it runs.

// LogContainer is a container as the log shipper sees it.
type LogContainer struct {
	ID      string            `json:"Id"`
	Labels  map[string]string `json:"Labels"`
	State   string            `json:"State"`
	Created int64             `json:"Created"` // Unix seconds
}

// LabeledContainers lists every container (running or stopped) that has
// the label.
func (c *Client) LabeledContainers(ctx context.Context, label string) ([]LogContainer, error) {
	f, _ := json.Marshal(map[string][]string{"label": {label}})
	var out []LogContainer
	err := c.doJSON(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, nil, &out)
	return out, err
}

// ContainerLogStream opens a container's log stream with timestamps. With
// follow it stays open while the container runs; a non-zero since skips
// older lines. The stream is in Docker's multiplexed format unless the
// container has a TTY. The caller closes it; cancelling ctx ends it.
func (c *Client) ContainerLogStream(ctx context.Context, id string, follow bool, since time.Time) (io.ReadCloser, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}}
	if follow {
		q.Set("follow", "1")
	}
	if !since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", q, nil, nil)
	if err != nil {
		return nil, c.wrapUnavailable(ctx, err)
	}
	return resp.Body, nil
}

// HostName returns the Docker host's name, or "" if Docker doesn't answer.
func (c *Client) HostName(ctx context.Context) string {
	var i struct{ Name string }
	if c.doJSON(ctx, http.MethodGet, "/info", nil, nil, &i) != nil {
		return ""
	}
	return i.Name
}

// AppLabel returns the SimplePanel app id of a listed container, or 0.
func (lc LogContainer) AppLabel() int64 {
	id, _ := strconv.ParseInt(lc.Labels["simplepanel.app"], 10, 64)
	return id
}
