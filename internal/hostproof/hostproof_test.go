package hostproof

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const nonce = "0123456789abcde"

type fake struct {
	pid, ppid, tty int
	comm, uid      string
	nspid, cgroup  string
}

func write(t *testing.T, ps ...fake) string {
	t.Helper()
	dir := t.TempDir()
	for _, p := range ps {
		d := filepath.Join(dir, strconv.Itoa(p.pid))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if p.uid == "" {
			p.uid = "0\t0\t0\t0"
		}
		if p.nspid == "" {
			p.nspid = strconv.Itoa(p.pid)
		}
		if p.cgroup == "" {
			p.cgroup = "0::/../../user.slice/user-1000.slice/session-3.scope"
		}
		for name, body := range map[string]string{
			"stat":   fmt.Sprintf("%d (%s) S %d %d %d %d -1 0 0 0 0 0 0 0 0 0 20 0 1 0 5000 0 0\n", p.pid, p.comm, p.ppid, p.pid, p.pid, p.tty),
			"status": "Name:\tx\nUid:\t" + p.uid + "\nNSpid:\t" + p.nspid + "\n",
			"cgroup": p.cgroup + "\n",
		} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

func TestCheck(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	sshd := fake{pid: 100, ppid: 1, comm: "sshd"}
	bash := fake{pid: 200, ppid: 100, tty: 34816, comm: "bash", uid: "1000\t1000\t1000\t1000"}
	sudo := fake{pid: 250, ppid: 200, tty: 34816, comm: "sudo"}
	good := fake{pid: 300, ppid: 250, tty: 34817, comm: nonce}
	with := func(f func(*fake)) fake { g := good; f(&g); return g }

	for name, tc := range map[string]struct {
		ps   []fake
		want string // "" means allowed
	}{
		"sudo over ssh":      {[]fake{sshd, bash, sudo, good}, ""},
		"console":            {[]fake{{pid: 100, ppid: 1, tty: 1025, comm: "login"}, with(func(f *fake) { f.ppid, f.tty = 100, 1025 })}, ""},
		"cgroup v1":          {[]fake{sshd, bash, sudo, with(func(f *fake) { f.cgroup = "2:cpu:/\n1:name=systemd:/user.slice/session-1.scope" })}, ""},
		"no such process":    {[]fake{sshd}, "container"},
		"another process":    {[]fake{sshd, bash, sudo, with(func(f *fake) { f.comm = "nginx" })}, "container"},
		"tricky name":        {[]fake{sshd, bash, sudo, with(func(f *fake) { f.comm = "x) S 1 (" + nonce })}, "container"},
		"not root":           {[]fake{sshd, bash, sudo, with(func(f *fake) { f.uid = "1000\t0\t0\t0" })}, "root"},
		"no terminal":        {[]fake{sshd, bash, sudo, with(func(f *fake) { f.tty = 0 })}, "terminal"},
		"docker exec -it":    {[]fake{{pid: 90, ppid: 1, comm: "containerd-shim"}, with(func(f *fake) { f.ppid, f.nspid, f.cgroup = 90, "300\t12", "0::/" })}, "container"},
		"pid=host, systemd":  {[]fake{sshd, bash, sudo, with(func(f *fake) { f.cgroup = "0::/../docker-" + id + ".scope" })}, "container"},
		"pid=host, cgroupfs": {[]fake{sshd, bash, sudo, with(func(f *fake) { f.cgroup = "0::/../" + id })}, "container"},
		"nsenter, own cgroup": {[]fake{{pid: 90, ppid: 1, comm: "containerd-shim", cgroup: "0::/system.slice/x.service"},
			with(func(f *fake) { f.ppid = 90 })}, "container"},
		"parent in container": {[]fake{{pid: 100, ppid: 1, comm: "sh", cgroup: "0::/docker/" + id}, with(func(f *fake) { f.ppid = 100 })}, "container"},
		"parent hidden":       {[]fake{with(func(f *fake) { f.ppid = 0 })}, "container"},
	} {
		err := Check(write(t, tc.ps...), 300, nonce)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
	if err := Check("", 300, nonce); err != ErrNoProc {
		t.Errorf("no /proc: %v", err)
	}
	if err := Check(write(t, with(func(f *fake) { f.comm = "" })), 300, ""); err == nil {
		t.Error("an empty nonce must not match")
	}
}
