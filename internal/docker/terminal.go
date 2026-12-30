package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
)

// TTY is an interactive command running in a container. Reads return what
// the terminal prints; writes are typed into it.
type TTY struct {
	ID     string
	c      *Client
	rwc    io.ReadWriteCloser
	cancel context.CancelFunc
	once   sync.Once
}

// TTYOptions describes the command to run and the terminal's size.
type TTYOptions struct {
	Cmd, Env   []string
	User       string // empty: the container's own user
	Cols, Rows int
}

// ExecTTY runs a command in a container with a terminal attached. Closing
// the TTY detaches from it; Docker leaves the command running, so the
// caller also has to end it.
func (c *Client) ExecTTY(ctx context.Context, containerID string, opt TTYOptions) (*TTY, error) {
	var created struct{ Id string }
	err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", nil, map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": true,
		"Cmd": opt.Cmd, "Env": opt.Env, "User": opt.User, "Privileged": false,
		"ConsoleSize": []int{opt.Rows, opt.Cols},
	}, &created)
	if err != nil {
		return nil, err
	}
	// The connection outlives this call, so it gets its own context; ctx
	// only bounds the start.
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	b, _ := json.Marshal(map[string]any{"Detach": false, "Tty": true, "ConsoleSize": []int{opt.Rows, opt.Cols}})
	resp, err := c.do(sctx, http.MethodPost, "/exec/"+created.Id+"/start", nil, bytes.NewReader(b), map[string]string{
		"Content-Type": "application/json", "Connection": "Upgrade", "Upgrade": "tcp",
	})
	if !stop() && err == nil { // ctx ended just as Docker answered
		resp.Body.Close()
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body.Close()
		cancel()
		return nil, errors.New("docker: the daemon didn't open an interactive connection")
	}
	return &TTY{ID: created.Id, c: c, rwc: rwc, cancel: cancel}, nil
}

func (t *TTY) Read(p []byte) (int, error)  { return t.rwc.Read(p) }
func (t *TTY) Write(p []byte) (int, error) { return t.rwc.Write(p) }

// Close detaches from the command. It is safe to call more than once.
func (t *TTY) Close() error {
	var err error
	t.once.Do(func() {
		err = t.rwc.Close()
		t.cancel()
	})
	return err
}

// Resize tells the command the terminal's new size.
func (t *TTY) Resize(ctx context.Context, cols, rows int) error {
	return t.c.doJSON(ctx, http.MethodPost, "/exec/"+t.ID+"/resize",
		url.Values{"w": {strconv.Itoa(cols)}, "h": {strconv.Itoa(rows)}}, nil, nil)
}

// State reports whether the command still runs and, if not, its exit code.
func (t *TTY) State(ctx context.Context) (running bool, code int, err error) {
	var info struct {
		Running  bool
		ExitCode *int
	}
	if err := t.c.doJSON(ctx, http.MethodGet, "/exec/"+t.ID+"/json", nil, nil, &info); err != nil {
		return false, -1, err
	}
	if info.ExitCode == nil {
		return info.Running, -1, nil
	}
	return info.Running, *info.ExitCode, nil
}

// ContainerGuard is what decides whether a container may be opened.
type ContainerGuard struct {
	State  struct{ Running bool }
	Config struct {
		Labels map[string]string
	}
	HostConfig struct {
		Privileged bool
		PidMode    string
	}
	Mounts []struct {
		Type        string
		Source      string
		Destination string
	}
}

func (c *Client) ContainerGuard(ctx context.Context, id string) (*ContainerGuard, error) {
	var out ContainerGuard
	if err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
