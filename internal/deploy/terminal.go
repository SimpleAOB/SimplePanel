package deploy

// Web terminal: a shell in one of a service's running containers.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// TerminalContainer is a running container a terminal can open in. It is
// named by its Swarm task, so callers never handle raw container IDs.
type TerminalContainer struct {
	Task      string `json:"task"`
	Slot      int    `json:"slot"`
	StartedAt int64  `json:"startedAt"`
	container string
}

// ErrNotRunning means the service has no running container to open.
var ErrNotRunning = errors.New("the service isn't running; start or deploy it first")

// ErrNoShell means the image has nothing to open a terminal with.
var ErrNoShell = errors.New("this image has no shell, so a terminal can't open in it. Images built from scratch or distroless leave it out on purpose")

// TerminalContainers lists app's running containers, newest first within
// each copy.
func (m *Manager) TerminalContainers(ctx context.Context, app *store.App) ([]TerminalContainer, error) {
	tasks, err := m.docker.ServiceTasks(ctx, app.ServiceName())
	if errors.Is(err, docker.ErrNotFound) {
		return []TerminalContainer{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []TerminalContainer{}
	for _, t := range tasks {
		if t.DesiredState == "running" && t.Status.State == "running" && t.Status.ContainerStatus.ContainerID != "" {
			out = append(out, TerminalContainer{Task: t.ID, Slot: t.Slot, StartedAt: t.Status.Timestamp.Unix(), container: t.Status.ContainerStatus.ContainerID})
		}
	}
	slices.SortFunc(out, func(a, b TerminalContainer) int {
		if a.Slot != b.Slot {
			return a.Slot - b.Slot
		}
		return int(b.StartedAt - a.StartedAt)
	})
	return out, nil
}

// TerminalOptions says what to open.
type TerminalOptions struct {
	Task       string // empty: the first running container
	Shell      string // "auto" (bash if the image has it), "bash" or "sh"
	Root       bool   // as root instead of the image's user
	Cols, Rows int
}

// ValidTerminalShell reports whether s is a shell TerminalOptions accepts.
func ValidTerminalShell(s string) bool { return s == "auto" || s == "bash" || s == "sh" }

// Terminal is an open shell.
type Terminal struct {
	*docker.TTY
	Container TerminalContainer
	user      string
	m         *Manager
	pid       int    // the shell's process ID inside the container
	head      []byte // output that arrived together with the process ID
}

// pidMark surrounds the shell's process ID, which our start script prints
// before anything else. It is taken out of the output.
const pidMark = 0x1e

// terminalScript prints the shell's process ID, then becomes the shell.
const terminalScript = `printf '\036%s\036' "$$"
case "$1" in
bash) exec bash;;
sh) exec sh;;
esac
command -v bash >/dev/null 2>&1 && exec bash
exec sh`

// OpenTerminal starts a shell in one of app's running containers.
func (m *Manager) OpenTerminal(ctx context.Context, app *store.App, opt TerminalOptions) (*Terminal, error) {
	if !ValidTerminalShell(opt.Shell) {
		return nil, errors.New("unknown shell")
	}
	cs, err := m.TerminalContainers(ctx, app)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, ErrNotRunning
	}
	c := cs[0]
	if opt.Task != "" {
		i := slices.IndexFunc(cs, func(c TerminalContainer) bool { return c.Task == opt.Task })
		if i < 0 {
			return nil, errors.New("that container has stopped; reconnect to open a running one")
		}
		c = cs[i]
	}
	g, err := m.docker.ContainerGuard(ctx, c.container)
	if err != nil {
		return nil, err
	}
	if err := checkTerminalTarget(g, app); err != nil {
		return nil, err
	}
	user := ""
	if opt.Root {
		user = "0"
	}
	tty, err := m.docker.ExecTTY(ctx, c.container, docker.TTYOptions{
		Cmd: []string{"sh", "-c", terminalScript, "sh", opt.Shell}, Env: []string{"TERM=xterm-256color"},
		User: user, Cols: opt.Cols, Rows: opt.Rows,
	})
	if err != nil {
		return nil, err
	}
	t := &Terminal{TTY: tty, Container: c, user: user, m: m}
	if err := t.start(ctx); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

// start waits for the shell's process ID, so that a shell we report as
// open can always be ended again.
func (t *Terminal) start(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { t.Close() })
	defer stop()
	var head []byte
	buf := make([]byte, 4<<10)
	for {
		n, err := t.TTY.Read(buf)
		head = append(head, buf[:n]...)
		pid, rest, ok := splitPID(head)
		if ok {
			t.pid, t.head = pid, rest
			return ctx.Err()
		}
		if err != nil || len(head) >= 4<<10 {
			if ctx.Err() != nil {
				return errors.New("the shell took too long to start")
			}
			// The script never ran: this is Docker's own error message.
			msg := strings.TrimSpace(string(head))
			if strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory") {
				return ErrNoShell
			}
			if msg == "" {
				msg = "the shell didn't start"
			}
			return errors.New(msg)
		}
	}
}

// splitPID takes the process ID our start script prints off the front.
func splitPID(b []byte) (pid int, rest []byte, ok bool) {
	if len(b) < 3 || b[0] != pidMark {
		return 0, nil, false
	}
	i := bytes.IndexByte(b[1:], pidMark)
	if i < 0 {
		return 0, nil, false
	}
	pid, err := strconv.Atoi(string(b[1 : 1+i]))
	if err != nil || pid < 2 {
		return 0, nil, false
	}
	return pid, b[i+2:], true
}

// Read returns what the shell prints.
func (t *Terminal) Read(p []byte) (int, error) {
	if len(t.head) > 0 {
		n := copy(p, t.head)
		t.head = t.head[n:]
		return n, nil
	}
	return t.TTY.Read(p)
}

// checkTerminalTarget refuses anything but app's own ordinary container.
// SimplePanel never creates apps with access to the server, but a shell in
// a container that has it (the panel's own, for example) would be a shell
// on the server, so this doesn't rely on that.
func checkTerminalTarget(g *docker.ContainerGuard, app *store.App) error {
	if g.Config.Labels["com.docker.swarm.service.name"] != app.ServiceName() {
		return errors.New("that container doesn't belong to this service")
	}
	if !g.State.Running {
		return ErrNotRunning
	}
	if g.HostConfig.Privileged || g.HostConfig.PidMode == "host" {
		return errors.New("terminals can't open in a container with access to the server")
	}
	for _, mt := range g.Mounts {
		if mt.Type == "bind" {
			return errors.New("terminals can't open in a container with server folders mounted into it")
		}
	}
	return nil
}

// TerminalUp reports whether t's container is still running.
func (m *Manager) TerminalUp(ctx context.Context, app *store.App, t *Terminal) bool {
	g, err := m.docker.ContainerGuard(ctx, t.Container.container)
	return err == nil && checkTerminalTarget(g, app) == nil
}

// End detaches and makes sure the shell is gone: Docker leaves it running
// when the connection closes. Ending the shell also hangs up what runs in
// the foreground, like closing an SSH session does.
func (t *Terminal) End(ctx context.Context) {
	t.Close()
	for _, sig := range []string{"HUP", "KILL"} {
		// The process ID is only ours for as long as the exec runs.
		if running, _, err := t.State(ctx); err != nil || !running {
			return
		}
		_, _, _, err := t.m.docker.ExecAs(ctx, t.Container.container, t.user, []string{"sh", "-c", fmt.Sprintf("kill -%s %d", sig, t.pid)}, nil, 4096)
		if err != nil {
			return
		}
		for i := 0; i < 10; i++ {
			if running, _, err := t.State(ctx); err != nil || !running {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
}
