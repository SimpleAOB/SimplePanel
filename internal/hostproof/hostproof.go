// Package hostproof checks that a request comes from a root shell in a
// terminal on the server itself, not from a container.
//
// SimplePanel runs in a container and sees the server's processes through
// the read-only /proc mount the installer adds. The caller names its
// process ID and proves the process is its own by setting the process's
// name to a random value the panel just made up: the kernel only lets a
// process rename itself. What the kernel then says about that process
// (user, PID namespace, cgroup, terminal, parents) can't be faked from
// inside a container:
//
//   - docker exec and docker run get their own PID namespace, so the ID
//     they name belongs to some other process on the server;
//   - docker run --pid=host shares the namespace, but its processes stay
//     in the container's cgroup, also after nsenter;
//   - cron jobs, scripts and ssh without a terminal have no terminal.
//
// Someone who already has root on the server, or full access to Docker's
// socket (which is the same thing), can still get around this, as they can
// around everything else on the server.
package hostproof

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// NonceLen is how long the proof is: the kernel keeps 15 bytes of a
// process name.
const NonceLen = 15

// ErrNoProc means the panel can't see the server's processes.
var ErrNoProc = errors.New("SimplePanel can't see this server's processes; run the install command again to add the missing /proc mount")

var errContainer = errors.New("this only works in a terminal on the server itself, not from a container or a docker command")

// Containers of every common runtime: Docker, containerd, Podman, CRI-O,
// Kubernetes, LXC.
var containerCgroup = regexp.MustCompile(`(^|[^0-9a-f])[0-9a-f]{64}($|[^0-9a-f])|docker[-/]|containerd[-/]|libpod|crio-|kubepods|(^|/)lxc|machine\.slice`)

// Programs that start containers: nothing below them is a login shell.
var runtimes = regexp.MustCompile(`^(containerd-shim.*|containerd|dockerd|runc|crun|conmon.*|docker-init)$`)

type process struct {
	pid, ppid, tty int
	comm           string
	start          string
}

// Check verifies that process pid, seen through the server's /proc at
// procDir, is named nonce and is a root process in a terminal on the
// server.
func Check(procDir string, pid int, nonce string) error {
	if procDir == "" {
		return ErrNoProc
	}
	if len(nonce) != NonceLen || pid < 2 {
		return errContainer
	}
	p, err := read(procDir, pid)
	if err != nil || p.comm != nonce {
		return errContainer
	}
	uids, err := status(procDir, pid, "Uid")
	if err != nil {
		return err
	}
	for _, u := range uids { // real, effective, saved, filesystem
		if u != "0" {
			return errors.New("run this as root, with sudo")
		}
	}
	if p.tty == 0 {
		return errors.New("run this yourself in a terminal on the server; scripts, cron jobs and ssh without a terminal can't use it")
	}
	// The process and everything above it, up to the server's init.
	for a, depth := p, 0; ; depth++ {
		if depth > 64 {
			return errContainer
		}
		if err := onHost(procDir, a); err != nil {
			return err
		}
		if a.ppid == 1 {
			break
		}
		if a.ppid == 0 { // started from another PID namespace
			return errContainer
		}
		if a, err = read(procDir, a.ppid); err != nil {
			return errContainer
		}
	}
	// Still the same process? IDs are reused once a process ends.
	if again, err := read(procDir, pid); err != nil || again.start != p.start || again.comm != nonce {
		return errContainer
	}
	return nil
}

func onHost(procDir string, p process) error {
	if runtimes.MatchString(p.comm) {
		return errContainer
	}
	// One ID per nested PID namespace: a process in a container has two.
	ids, err := status(procDir, p.pid, "NSpid")
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return errContainer
	}
	b, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(p.pid), "cgroup"))
	if err != nil {
		return fmt.Errorf("can't check where the command runs: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if f := strings.SplitN(line, ":", 3); len(f) != 3 || containerCgroup.MatchString(f[2]) {
			return errContainer
		}
	}
	return nil
}

// read parses /proc/<pid>/stat. The name is in parentheses and may contain
// anything, so the fields after it start at the last ")".
func read(procDir string, pid int) (process, error) {
	b, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "stat"))
	if err != nil {
		return process{}, err
	}
	s := string(b)
	i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if i < 0 || j < i {
		return process{}, errors.New("bad stat")
	}
	f := strings.Fields(s[j+1:]) // f[0] is field 3 of proc(5)
	if len(f) < 20 {
		return process{}, errors.New("bad stat")
	}
	ppid, err1 := strconv.Atoi(f[1])
	tty, err2 := strconv.Atoi(f[4])
	if err := errors.Join(err1, err2); err != nil {
		return process{}, err
	}
	return process{pid: pid, ppid: ppid, tty: tty, comm: s[i+1 : j], start: f[19]}, nil
}

func status(procDir string, pid int, key string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "status"))
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, key+":"); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return f, nil
			}
		}
	}
	return nil, fmt.Errorf("the server's kernel doesn't report %s, which is needed to check where the command runs", key)
}
