package deploy

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// healthEngine answers image inspects: images named "*hc*" declare a
// HEALTHCHECK.
func healthEngine(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/images/") && strings.Contains(r.URL.Path, "hc"):
			io.WriteString(w, `{"Config":{"Healthcheck":{"Test":["CMD-SHELL","curl -f localhost"]}}}`)
		case strings.Contains(r.URL.Path, "/images/") && strings.Contains(r.URL.Path, "off"):
			io.WriteString(w, `{"Config":{"Healthcheck":{"Test":["NONE"]}}}`)
		case strings.Contains(r.URL.Path, "/images/"):
			io.WriteString(w, `{"Config":{}}`)
		default:
			http.NotFound(w, r)
		}
	})}}
	srv.Start()
	t.Cleanup(srv.Close)
	m := NewManager(Config{Network: "simplepanel", ProxyDir: t.TempDir(), WorkDir: t.TempDir()}, st, docker.New(sock), slog.New(slog.NewTextHandler(io.Discard, nil)))
	return m, st
}

func TestHealthPlan(t *testing.T) {
	ctx := context.Background()
	m, st := healthEngine(t)
	p, _ := st.CreateProject(ctx, "shop")
	app := &store.App{ProjectID: p.ID, Name: "api", Source: "image", Image: "api:1", Replicas: 1, ImagePort: 3000}
	if err := st.CreateApp(ctx, app); err != nil {
		t.Fatal(err)
	}

	// No domain: an internal API waits for the port its image declares...
	if plan := m.healthPlan(ctx, app, "api:1"); plan.Check == nil || !slices.Equal(plan.Check.Test, []string{"CMD", probePath, "tcp", "3000"}) {
		t.Fatalf("internal app: %+v", plan)
	}
	// ...and a worker with no declared port gets no check.
	worker := *app
	worker.ImagePort = 0
	if plan := m.healthPlan(ctx, &worker, "api:1"); plan.Check != nil || plan.Mount {
		t.Fatalf("worker got a check: %+v", plan)
	}

	// Domains: wait for every port they use (port 0 is the image's 3000).
	for _, d := range []*store.Domain{{AppID: app.ID, Host: "api.example.com", Port: 0, HTTPS: true}, {AppID: app.ID, Host: "api.example.com", Path: "/metrics", Port: 9100}} {
		if err := st.CreateDomain(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	plan := m.healthPlan(ctx, app, "api:1")
	if plan.Check == nil || !plan.Mount {
		t.Fatalf("want the built-in check, got %+v", plan)
	}
	if want := []string{"CMD", probePath, "tcp", "3000", "9100"}; !slices.Equal(plan.Check.Test, want) {
		t.Fatalf("test = %v, want %v", plan.Check.Test, want)
	}
	if plan.Check.StartPeriod != int64(DefaultHealthStart*time.Second) || plan.Check.StartInterval != int64(2*time.Second) || plan.Check.Retries != 3 {
		t.Fatalf("timing %+v", plan.Check)
	}
	if !strings.Contains(plan.Summary, "ports 3000, 9100") {
		t.Errorf("summary %q", plan.Summary)
	}

	// The image's own HEALTHCHECK wins in automatic mode...
	if plan := m.healthPlan(ctx, app, "api:hc"); plan.Check != nil || plan.Mount {
		t.Fatalf("image check should be kept: %+v", plan)
	}
	// ...but not HEALTHCHECK NONE.
	if plan := m.healthPlan(ctx, app, "api:off"); plan.Check == nil {
		t.Fatal("HEALTHCHECK NONE counts as no check")
	}

	// A health URL, with a longer start timeout.
	app.HealthCheck, app.HealthPath, app.HealthStart = "http", "/healthz", 900
	plan = m.healthPlan(ctx, app, "api:hc")
	if want := []string{"CMD", probePath, "http", "3000", "/healthz"}; plan.Check == nil || !slices.Equal(plan.Check.Test, want) {
		t.Fatalf("http check = %+v", plan.Check)
	}
	if plan.Check.StartPeriod != int64(900*time.Second) || plan.Wait != 17*time.Minute {
		t.Fatalf("start %d wait %v", plan.Check.StartPeriod, plan.Wait)
	}

	// Off turns the image's own check off too.
	app.HealthCheck = "off"
	if plan := m.healthPlan(ctx, app, "api:hc"); plan.Check == nil || plan.Check.Test[0] != "NONE" || plan.Mount {
		t.Fatalf("off: %+v", plan)
	}

	// Databases never get one.
	db := &store.App{ID: 99, Kind: "postgres", ProjectName: "shop", Name: "db"}
	if plan := m.healthPlan(ctx, db, "postgres:17"); plan.Check != nil {
		t.Fatal("databases keep their own setup")
	}
}

func TestApplyHealth(t *testing.T) {
	m := &Manager{cfg: Config{Network: "simplepanel"}}
	app := &store.App{ID: 1, ProjectName: "p", Name: "web", Kind: "app", Replicas: 1, StopGrace: 45}
	spec, err := m.ServiceSpec(app, "nginx")
	if err != nil {
		t.Fatal(err)
	}
	m.applyHealth(&spec, app, HealthPlan{Check: probeCheck([]string{"tcp", "80"}, 60), Mount: true})
	cs := spec.TaskTemplate.ContainerSpec
	if cs.StopGracePeriod != int64(45*time.Second) {
		t.Errorf("grace %d", cs.StopGracePeriod)
	}
	last := cs.Mounts[len(cs.Mounts)-1]
	if last.Source != ProbeVolume || last.Target != probeDir || !last.ReadOnly {
		t.Errorf("probe mount %+v", last)
	}
	if spec.UpdateConfig.Order != "start-first" {
		t.Error("apps must keep start-first updates")
	}
}

func TestValidHealthPath(t *testing.T) {
	for _, ok := range []string{"/", "/health", "/api/v1/ready?full=1"} {
		if err := ValidHealthPath(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "health", "/a b", "/a\r\nHost: x", strings.Repeat("/a", 200)} {
		if ValidHealthPath(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
