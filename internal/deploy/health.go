package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// Zero-downtime updates.
//
// Apps update "start-first": Swarm starts the new task, waits until it is
// running, then stops the old one. Without a health check "running" means
// only that the process started, so traffic moved to a copy that was still
// booting and every request failed until it listened. So every app with a
// domain gets a readiness check: Swarm adds the new task to the load
// balancer, and stops the old one, only once the check passes.
//
// App images often have no shell, curl or wget, so the check is a small
// static binary (cmd/spprobe) that SimplePanel copies into a Docker volume
// and mounts read-only into the app's containers.

const (
	// ProbeVolume holds the readiness check binary.
	ProbeVolume = "simplepanel-probe"
	probeDir    = "/.simplepanel"
	probePath   = probeDir + "/spprobe"

	// DefaultHealthStart is how long a new version may take to become
	// ready before Swarm gives up on it and keeps the old one.
	DefaultHealthStart = 5 * 60
	// MaxHealthStart and MaxStopGrace bound the advanced settings.
	MaxHealthStart = 60 * 60
	MaxStopGrace   = 10 * 60
)

// Health check timing: check every 2 s while the new version starts, so it
// gets traffic soon after it is ready, then every 30 s. Three failures in a
// row after that (about 1.5 minutes not answering) restart the container.
const (
	healthStartInterval = 2 * time.Second
	healthInterval      = 30 * time.Second
	healthTimeout       = 5 * time.Second
	healthRetries       = 3
)

// HealthModes are the values of App.HealthCheck.
var HealthModes = []string{"", "http", "off"}

// ValidHealthPath checks a health check URL path such as /health.
func ValidHealthPath(p string) error {
	if !strings.HasPrefix(p, "/") || len(p) > 200 {
		return errors.New("the health check path must start with / (for example /health)")
	}
	for _, r := range p {
		if r <= ' ' || r == 0x7f {
			return errors.New("the health check path can't contain spaces or control characters")
		}
	}
	return nil
}

// HealthPlan is how a deploy decides an app's new version is ready.
type HealthPlan struct {
	Check *docker.Healthcheck // nil: keep the image's own (or none)
	Mount bool                // mount the probe volume
	// Summary explains the choice in plain words for the deploy log and
	// the app page.
	Summary string
	// Wait is how long a deploy waits for the new version to be ready.
	Wait time.Duration
}

// HealthStart is the app's start timeout in seconds.
func HealthStart(a *store.App) int {
	if a.HealthStart > 0 {
		return min(a.HealthStart, MaxHealthStart)
	}
	return DefaultHealthStart
}

// webPorts are the container ports the app's domains send traffic to.
func (m *Manager) webPorts(ctx context.Context, app *store.App) []int {
	seen := map[int]bool{}
	if ds, err := m.store.Domains(ctx, app.ID); err == nil {
		for _, d := range ds {
			seen[app.RoutePort(d.Port)] = true
		}
	}
	if app.AutoDomain {
		if base, _ := m.store.Setting(ctx, "wildcard_domain"); base != "" {
			seen[m.AutoPort(ctx, app)] = true
		}
	}
	var out []int
	for p := range seen {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

func probeCheck(args []string, start int) *docker.Healthcheck {
	return &docker.Healthcheck{
		Test:          append([]string{"CMD", probePath}, args...),
		Interval:      int64(healthInterval),
		Timeout:       int64(healthTimeout),
		StartPeriod:   int64(time.Duration(start) * time.Second),
		StartInterval: int64(healthStartInterval),
		Retries:       healthRetries,
	}
}

// healthPlan decides the readiness check for an app's next deploy. image
// is the local image (to see whether it has its own HEALTHCHECK).
func (m *Manager) healthPlan(ctx context.Context, app *store.App, image string) HealthPlan {
	start := HealthStart(app)
	plan := HealthPlan{Wait: time.Duration(start)*time.Second + 2*time.Minute}
	if app.IsDatabase() {
		plan.Summary = "Databases restart in place (two copies can't share their data)."
		return plan
	}
	if app.HealthCheck == "off" {
		plan.Check = &docker.Healthcheck{Test: []string{"NONE"}}
		plan.Summary = "Health check off: traffic moves to a new version as soon as its container starts."
		return plan
	}
	ports := m.webPorts(ctx, app)
	if app.HealthCheck == "http" && app.HealthPath != "" {
		port := app.RoutePort(app.HTTPPort)
		if len(ports) > 0 {
			port = ports[0]
		}
		plan.Check = probeCheck([]string{"http", strconv.Itoa(port), app.HealthPath}, start)
		plan.Mount = true
		plan.Summary = fmt.Sprintf("Traffic moves to a new version once GET %s on port %d answers.", app.HealthPath, port)
		return plan
	}
	// image is "" before the first deploy: nothing to inspect yet.
	if image != "" && m.imageHasHealthcheck(ctx, image) {
		plan.Summary = "Traffic moves to a new version once the image's own health check passes."
		return plan
	}
	internal := false
	if len(ports) == 0 {
		if app.ImagePort == 0 {
			plan.Summary = "No domain and no declared port, so no traffic to hand over: a new version replaces the old one once it starts."
			return plan
		}
		// No domain, but the image declares a port: other apps in the
		// project may call it over the internal address.
		ports, internal = []int{app.ImagePort}, true
	}
	args := []string{"tcp"}
	list := make([]string, len(ports))
	for i, p := range ports {
		args = append(args, strconv.Itoa(p))
		list[i] = strconv.Itoa(p)
	}
	plan.Check = probeCheck(args, start)
	plan.Mount = true
	word := "port"
	if len(ports) > 1 {
		word = "ports"
	}
	plan.Summary = fmt.Sprintf("Traffic moves to a new version once it accepts connections on %s %s.", word, strings.Join(list, ", "))
	if internal {
		plan.Summary = fmt.Sprintf("Requests from other apps move to a new version once it accepts connections on port %d (the port its image declares).", app.ImagePort)
	}
	return plan
}

func (m *Manager) imageHasHealthcheck(ctx context.Context, image string) bool {
	own, err := m.docker.ImageHasHealthcheck(ctx, image)
	return err == nil && own
}

// applyHealth puts plan into spec.
func (m *Manager) applyHealth(spec *docker.ServiceSpec, app *store.App, plan HealthPlan) {
	cs := &spec.TaskTemplate.ContainerSpec
	cs.Healthcheck = plan.Check
	if plan.Mount {
		cs.Mounts = append(cs.Mounts, docker.Mount{Type: "volume", Source: ProbeVolume, Target: probeDir, ReadOnly: true})
	}
	if app.StopGrace > 0 {
		cs.StopGracePeriod = int64(time.Duration(min(app.StopGrace, MaxStopGrace)) * time.Second)
	}
}

// ensureProbe copies the readiness check binary into ProbeVolume, once per
// panel start (and again if the binary changed).
func (m *Manager) ensureProbe(ctx context.Context) error {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	path := m.cfg.ProbeBin
	if path == "" {
		return errors.New("no readiness check binary configured")
	}
	bin, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading the readiness check binary: %w", err)
	}
	sum := sha256.Sum256(bin)
	if m.probeSum == sum {
		return nil
	}
	img, err := m.helperImage(ctx)
	if err != nil {
		return err
	}
	var stderr tailWriter
	// Written to a temporary name and renamed, so a check that runs while
	// the binary is replaced still finds a whole file.
	code, err := m.docker.RunContainer(ctx, docker.RunOptions{
		Image: img,
		Cmd: []string{"sh", "-c", `set -e
cat > /probe/.spprobe.new
chmod 0755 /probe/.spprobe.new
mv -f /probe/.spprobe.new /probe/spprobe`},
		Mounts: []docker.Mount{{Type: "volume", Source: ProbeVolume, Target: "/probe"}},
	}, bytes.NewReader(bin), io.Discard, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("installing the readiness check failed (code %d): %s", code, stderr.String())
	}
	m.probeSum = sum
	return nil
}

// prepareHealth works out the app's readiness check and makes sure the
// probe binary is in place. If the probe can't be installed the deploy
// goes ahead without a check (as before) rather than failing.
func (m *Manager) prepareHealth(ctx context.Context, app *store.App, image string, lb *logBuf) HealthPlan {
	plan := m.healthPlan(ctx, app, image)
	if plan.Mount {
		if err := m.ensureProbe(ctx); err != nil {
			m.log.Warn("readiness check unavailable", "err", err)
			lb.Printf("Warning: couldn't set up the readiness check (%v); updating without it", err)
			return HealthPlan{Wait: plan.Wait, Summary: "No readiness check (it couldn't be set up)."}
		}
	}
	return plan
}

// Readiness describes an app's zero-downtime update setup for its page:
// what the next update waits for, and whether the running service still
// needs a deploy to get it.
type Readiness struct {
	Summary     string `json:"summary"`
	NeedsDeploy bool   `json:"needsDeploy"`
}

// Readiness works out the app's readiness check against the image its
// service runs now. It never installs anything.
func (m *Manager) Readiness(ctx context.Context, app *store.App) Readiness {
	image := ""
	var running *docker.Healthcheck
	deployed := false
	if snap := m.snapshot(ctx); snap != nil && snap.err == nil {
		if svc := snap.services[app.ServiceName()]; svc != nil {
			deployed = true
			image = svc.Spec.TaskTemplate.ContainerSpec.Image
			running = svc.Spec.TaskTemplate.ContainerSpec.Healthcheck
		}
	}
	plan := m.healthPlan(ctx, app, image)
	r := Readiness{Summary: plan.Summary}
	if deployed && !app.IsDatabase() {
		r.NeedsDeploy = !sameCheck(running, plan.Check)
	}
	return r
}

func sameCheck(a, b *docker.Healthcheck) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return slices.Equal(a.Test, b.Test) && a.StartPeriod == b.StartPeriod
}
