package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
)

// The build fence
//
// Build steps run code from the repository and its packages. They need the
// internet, but nothing on this server or its private network. Each build
// slot gets a bridge network of its own (so parallel builds can't see each
// other), and firewall rules on the server drop everything a build sends to
// a private address or to the server itself.
//
// The rules live in iptables' "mangle" table, in chains of our own: Docker
// and firewall tools such as ufw manage the "filter" table and would remove
// or bypass rules there, and mangle runs whichever firewall backend Docker
// uses. They match after port forwarding is resolved, so a port the server
// publishes for a container counts as the private address behind it.
//
// Two exceptions: ports 80 and 443 on a public address of this server, which
// anyone on the internet can use (a site build may call an API hosted here
// by its domain), and the DNS servers Docker forwards lookups to from inside
// the build container (older Docker versions only).
//
// The rules are put in place before every build, and a build doesn't start
// without them.

const (
	fencePrefix = "sp-build" // bridge interface names: sp-build0, sp-build1...
	fenceLabel  = "simplepanel.build"
	bridgeName  = "com.docker.network.bridge.name"
	bridgeICC   = "com.docker.network.bridge.enable_icc"
	// maxFetch caps a file that ADD downloads.
	maxFetch = 2 << 30
)

// privateRanges is every IPv4 range that isn't the public internet.
var privateRanges = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4",
}

// fenceRules is the iptables-restore input for the fence's chains.
func fenceRules(dns []string) string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	p("*mangle")
	p(":SP-BUILD-WEB - [0:0]")
	p(":SP-BUILD-FWD - [0:0]")
	p(":SP-BUILD-IN - [0:0]")
	// The address the build asked for, before port forwarding.
	for _, r := range privateRanges {
		p("-A SP-BUILD-WEB -m conntrack --ctorigdst %s -j DROP", r)
	}
	p("-A SP-BUILD-WEB -j ACCEPT")
	for _, chain := range []string{"SP-BUILD-FWD", "SP-BUILD-IN"} {
		for _, ip := range dns {
			p("-A %s -d %s/32 -p udp --dport 53 -j ACCEPT", chain, ip)
			p("-A %s -d %s/32 -p tcp --dport 53 -j ACCEPT", chain, ip)
		}
		for _, port := range []int{80, 443} {
			p("-A %s -p tcp -m conntrack --ctorigdstport %d -j SP-BUILD-WEB", chain, port)
		}
	}
	for _, r := range privateRanges {
		p("-A SP-BUILD-FWD -d %s -j DROP", r)
	}
	p("-A SP-BUILD-IN -j DROP")
	p("COMMIT")
	return b.String()
}

// fenceScript loads the rules from stdin and sends all build traffic
// through them. iptables-restore replaces the chains in one step, so there
// is no moment without them for builds already running.
const fenceScript = `set -e
rules=$(cat)
use() {
  printf '%s\n' "$rules" | "$1-restore" -w 20 --noflush || return 1
  for h in "FORWARD SP-BUILD-FWD" "INPUT SP-BUILD-IN"; do
    set -- "$1" $h
    "$1" -w 20 -t mangle -C "$2" -i ` + fencePrefix + `+ -j "$3" 2>/dev/null ||
      "$1" -w 20 -t mangle -I "$2" 1 -i ` + fencePrefix + `+ -j "$3" || return 1
  done
}
command -v iptables >/dev/null || { echo "iptables is missing from the SimplePanel image" >&2; exit 1; }
use iptables && exit 0
command -v iptables-legacy >/dev/null && use iptables-legacy`

var extServersRe = regexp.MustCompile(`(?m)^# ExtServers: \[(.*)\]`)

// lookupServers reads the DNS servers that lookups go to from inside a
// container, from the panel's own resolv.conf (Docker writes the same one
// for every container). Servers marked host(...) are asked by Docker itself
// and need no exception.
func lookupServers(resolvConf string) []string {
	var list []string
	if m := extServersRe.FindStringSubmatch(resolvConf); m != nil {
		list = strings.Fields(m[1])
	} else {
		for _, l := range strings.Split(resolvConf, "\n") {
			if f := strings.Fields(l); len(f) > 1 && f[0] == "nameserver" {
				list = append(list, f[1])
			}
		}
	}
	var out []string
	for _, s := range list {
		if ip, err := netip.ParseAddr(s); err == nil && ip.Is4() && !ip.IsLoopback() {
			out = append(out, ip.String())
		}
	}
	return out
}

// buildFence prepares the network of a build slot and returns its name.
func (m *Manager) buildFence(ctx context.Context, slot int) (string, error) {
	m.fenceMu.Lock()
	defer m.fenceMu.Unlock()
	img, err := m.publicImage(ctx)
	if err != nil {
		return "", err
	}
	resolv, _ := os.ReadFile("/etc/resolv.conf")
	var stderr tailWriter
	code, err := m.docker.RunContainer(ctx, docker.RunOptions{
		Image: img, Entrypoint: []string{"/bin/sh", "-c"}, Cmd: []string{fenceScript},
		Network: "host", CapAdd: []string{"NET_ADMIN"},
	}, strings.NewReader(fenceRules(lookupServers(string(resolv)))), io.Discard, &stderr)
	if err != nil {
		return "", fmt.Errorf("setting up the firewall rules: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("setting up the firewall rules failed (code %d): %s", code, stderr.String())
	}

	name := fmt.Sprintf("%s%d", fencePrefix, slot)
	n, err := m.docker.NetworkInspect(ctx, name)
	if err == nil {
		// The rules go by interface name, so it has to be the right one.
		if n.Driver == "bridge" && n.Options[bridgeName] == name && n.Options[bridgeICC] == "false" && !n.EnableIPv6 {
			return name, nil
		}
		if err := m.docker.NetworkRemove(ctx, name); err != nil {
			return "", fmt.Errorf("replacing the network %s: %w", name, err)
		}
	} else if !errors.Is(err, docker.ErrNotFound) {
		return "", err
	}
	labels := map[string]string{"simplepanel.managed": "true", fenceLabel: "true"}
	if err := m.docker.BridgeCreate(ctx, name, labels, map[string]string{bridgeName: name, bridgeICC: "false"}); err != nil {
		return "", fmt.Errorf("creating the build network: %w", err)
	}
	return name, nil
}

// guardBuild applies guardDockerfile to the build in ctxDir and returns the
// name of the Dockerfile to build.
func (m *Manager) guardBuild(ctx context.Context, ctxDir, dockerfile, network string, regs []docker.RegistryAuth, lb *logBuf) (string, error) {
	file := filepath.Join(ctxDir, filepath.FromSlash(dockerfile))
	// A folder in the path may be a symlink out of the clone.
	if _, err := insideRepo(ctxDir, filepath.Dir(file)); err != nil {
		return "", fmt.Errorf("%s: %w", dockerfile, err)
	}
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	f.Close()
	if err != nil {
		return "", err
	}
	if len(b) > 1<<20 {
		return "", fmt.Errorf("%s is larger than 1 MB", dockerfile)
	}
	info, err := m.docker.Info(ctx)
	if err != nil {
		return "", err
	}
	bases := map[string]baseImage{}
	fresh := false
	text, changed, err := guardDockerfile(string(b), dockerfileGuard{
		Platform: "linux/" + goArch(info.Architecture),
		Base: func(ref string) (baseImage, error) {
			if bi, ok := bases[ref]; ok {
				return bi, nil
			}
			var auth *docker.RegistryAuth
			for i := range regs {
				if regs[i].Server == docker.RegistryHost(ref) {
					auth = &regs[i]
				}
			}
			perr := m.docker.ImagePull(ctx, ref, auth, nil)
			o, err := m.docker.ImageOrigin(ctx, ref)
			if err != nil {
				if perr != nil {
					err = perr
				}
				return baseImage{}, fmt.Errorf("base image %s: %w", ref, err)
			}
			bases[ref] = baseImage{Env: o.Env, OnBuild: o.Triggers}
			return bases[ref], nil
		},
		Fetch: func(url, name string) error {
			if !fresh { // the repository may have a file or link by this name
				if err := os.RemoveAll(filepath.Join(ctxDir, addDir)); err != nil {
					return err
				}
				fresh = true
			}
			lb.Printf("Downloading %s", url)
			return m.fetchFenced(ctx, network, url, filepath.Join(ctxDir, filepath.FromSlash(name)))
		},
	})
	if err != nil || !changed {
		return dockerfile, err
	}
	name := addDir + ".Dockerfile"
	p := filepath.Join(ctxDir, name)
	if err := os.RemoveAll(p); err != nil {
		return "", err
	}
	return name, os.WriteFile(p, []byte(text), 0o644)
}

// goArch turns the machine name Docker reports into the one images use.
func goArch(machine string) string {
	switch machine {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return machine
}

// fetchFenced downloads url from inside the build network into dst.
func (m *Manager) fetchFenced(ctx context.Context, network, url, dst string) error {
	img, err := m.publicImage(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // the mode Docker gives such files
	if err != nil {
		return err
	}
	defer f.Close()
	var stderr tailWriter
	code, err := m.docker.RunContainer(ctx, docker.RunOptions{
		Image: img, Cmd: []string{"build-fetch", url}, Network: network, NoLog: true,
	}, nil, f, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New(orDefault(stderr.String(), "the download failed"))
	}
	return f.Close()
}

// BuildFetch downloads url to w. It is what the helper container runs.
func BuildFetch(url string, w io.Writer) error {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = time.Minute
	resp, err := (&http.Client{Transport: tr}).Get(url)
	if err != nil {
		return fmt.Errorf("the download failed (builds can't reach this server's private network): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the download failed: the server answered %s", resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, maxFetch+1))
	if err != nil {
		return fmt.Errorf("the download stopped early: %w", err)
	}
	if n > maxFetch {
		return errors.New("the file is larger than 2 GB")
	}
	return nil
}
