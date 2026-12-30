// Command simplepanel runs the SimplePanel server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/api"
	"github.com/SimpleAOB/SimplePanel/internal/backup"
	"github.com/SimpleAOB/SimplePanel/internal/cleanup"
	"github.com/SimpleAOB/SimplePanel/internal/cron"
	"github.com/SimpleAOB/SimplePanel/internal/deploy"
	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/gitprovider"
	"github.com/SimpleAOB/SimplePanel/internal/logship"
	"github.com/SimpleAOB/SimplePanel/internal/monitor"
	"github.com/SimpleAOB/SimplePanel/internal/notify"
	"github.com/SimpleAOB/SimplePanel/internal/publicproxy"
	"github.com/SimpleAOB/SimplePanel/internal/store"
	"github.com/SimpleAOB/SimplePanel/internal/update"
	"github.com/SimpleAOB/SimplePanel/internal/web"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "public-proxy" {
		runPublicProxy()
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "build-fetch" {
		// Runs in a helper container on a build's fenced network.
		if err := deploy.BuildFetch(os.Args[2], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		// Nothing else is run through this binary: in particular, there is
		// no command to recover the owner's account from inside a container.
		fmt.Fprintf(os.Stderr, "simplepanel: unknown command %q. To recover the owner's account, run \"sudo simplepanel-recover\" in a terminal on the server itself.\n", os.Args[1])
		os.Exit(2)
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	listen := env("SP_LISTEN", ":3000")
	dataDir := env("SP_DATA_DIR", "/data")
	sock := env("SP_DOCKER_SOCKET", "/var/run/docker.sock")

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	workDir := filepath.Join(dataDir, "builds")
	_ = os.RemoveAll(workDir) // leftovers from an interrupted build
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return err
	}

	st, err := store.Open(filepath.Join(dataDir, "simplepanel.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dc := docker.New(sock)
	// Don't let a hung Docker stop the panel from starting: it serves the
	// UI and says "Docker is not responding" until Docker answers.
	nctx, ncancel := context.WithTimeout(ctx, 10*time.Second)
	defer ncancel()
	if err := dc.Negotiate(nctx); err != nil {
		log.Warn("docker not reachable yet; deploys will fail until it is", "err", err)
	} else if info, err := dc.Info(nctx); err == nil {
		log.Info("docker connected", "version", info.ServerVersion, "swarm", info.Swarm.LocalNodeState)
		if info.Swarm.LocalNodeState != "active" {
			log.Warn("Docker Swarm is not active; run `docker swarm init` (the installer does this for you)")
		}
	}

	if err := st.FailStaleDeployments(ctx); err != nil {
		return err
	}
	if err := st.FailStaleBackups(ctx); err != nil {
		return err
	}
	if err := st.FailStaleCronRuns(ctx); err != nil {
		return err
	}
	tmpDir := filepath.Join(dataDir, "tmp")
	_ = os.RemoveAll(tmpDir) // leftovers from an interrupted backup

	dm := deploy.NewManager(deploy.Config{
		Network:      env("SP_NETWORK", "simplepanel"),
		ProxySvc:     env("SP_PROXY_SERVICE", "simplepanel-traefik"),
		EdgePool:     env("SP_EDGE_POOL", deploy.DefaultEdgePool),
		ProxyDir:     env("SP_TRAEFIK_DIR", "/etc/traefik/dynamic"),
		WorkDir:      workDir,
		PanelSvc:     env("SP_PANEL_SERVICE", "simplepanel"),
		PanelPort:    3000,
		EndpointMode: env("SP_ENDPOINT_MODE", "vip"),
		HelperImage:  env("SP_HELPER_IMAGE", deploy.DefaultHelperImage),
		PublicImage:  env("SP_PUBLIC_IMAGE", ""),
		HostProc:     hostProc(),
		ProbeBin:     env("SP_PROBE_BIN", "/usr/local/lib/simplepanel/spprobe"),
	}, st, dc, log)

	notifier := notify.New(st, log)
	notifier.BaseURL = func() string {
		if pd, _ := st.Setting(context.Background(), "panel_domain"); pd != "" {
			return "https://" + pd
		}
		if v := env("SP_PUBLIC_URL", ""); v != "" {
			return v
		}
		v, _ := st.Setting(context.Background(), "public_url")
		return v
	}
	gits := gitprovider.New()
	crons := cron.New(st, dm, dc, notifier, log)
	srv := api.New(st, dc, dm, web.FS(), log, version)
	srv.UseV03(gits, crons)
	dm.GitAuth = func(ctx context.Context, app *store.App) (string, error) {
		p, err := st.GitProvider(ctx, app.GitProviderID)
		if err != nil {
			return "", nil // disconnected: fall back to the app's own token
		}
		// The connection's token is only for the linked repository: if the
		// app's URL was changed to point elsewhere, don't send it there.
		if want := gits.RepoCloneURL(p, app.GitRepo); !sameRepoURL(app.GitURL, want) {
			return "", fmt.Errorf("the app's Git URL (%s) isn't the linked repository %s on %s; pick the repository again in the app's settings", app.GitURL, app.GitRepo, p.Name)
		}
		return gits.CloneToken(ctx, p, app.GitRepo)
	}
	// Log shipping: the panel follows the logs of the services that log
	// destinations want and sends them out (nothing runs without one).
	ships := logship.New(st, dc, log)
	ships.Start(ctx)
	srv.UseLogShipping(ships)
	crons.OnFinish = func(app *store.App, job *store.CronJob, output string) {
		ships.ShipText(app, "cron", job.Name, output)
	}
	dm.OnCommit = srv.GitOnCommit
	dm.OnDeploy = func(app *store.App, d *store.Deployment) {
		srv.GitOnDeploy(app, d)
		if full, err := st.Deployment(context.Background(), d.ID); err == nil {
			ships.ShipText(app, "build", "", full.Log) // secrets are already masked
		}
		if ev, ok := api.PreviewEvent(app, d, srv.PreviewURL(app)); ok {
			notifier.Send(ev)
			return
		}
		ev := notify.Event{ProjectID: app.ProjectID, Project: app.ProjectName, Service: app.Name,
			Link: fmt.Sprintf("/#/p/%d/a/%d/deployments", app.ProjectID, app.ID)}
		if d.Status == "failed" {
			ev.Type, ev.Level = notify.DeployFailed, "error"
			ev.Title = fmt.Sprintf("Deploy of %s/%s failed", app.ProjectName, app.Name)
			ev.Message = fmt.Sprintf("Deployment #%d (%s): %s", d.ID, d.Trigger, d.Log)
		} else {
			ev.Type, ev.Level = notify.DeploySucceeded, "success"
			ev.Title = fmt.Sprintf("%s/%s deployed", app.ProjectName, app.Name)
			ev.Message = fmt.Sprintf("Deployment #%d (%s) is live.", d.ID, d.Trigger)
		}
		notifier.Send(ev)
	}
	watchDocker(dc, notifier)
	backups := backup.New(st, dm, notifier, log, tmpDir)
	backups.Start(ctx)
	mon := monitor.New(monitor.Config{ProcDir: os.Getenv("SP_PROC_DIR"), DiskPath: dataDir}, st, dc, dm, notifier, log)
	mon.Start(ctx)
	dm.Capacity = func() deploy.Capacity {
		mi, err := mon.Memory()
		if err != nil || mi.Total == 0 {
			return deploy.Capacity{}
		}
		return deploy.NewCapacity(int(mi.Total>>20), deploy.LoadResourceSettings(context.Background(), st))
	}
	if err := dm.SyncProxy(ctx); err != nil {
		log.Warn("could not write proxy config", "err", err)
	}

	// Each project's apps get their own network: attach the proxy to every
	// project, then move apps deployed before that off the shared network.
	if err := dm.SyncProxyNetworks(ctx); err != nil {
		log.Warn("could not attach the proxy to project networks", "err", err)
	}
	dm.WatchProxyNetworks(ctx)
	go dm.MigrateNetworks(ctx)

	crons.Start(ctx)
	dm.StartRunArchiver(ctx)
	go dm.SyncPublic(ctx)
	srv.Use(backups, mon, notifier)
	srv.StartJanitor(ctx)

	updater := update.New(update.Config{
		Repo:    env("SP_UPDATE_REPO", update.DefaultRepo),
		Image:   env("SP_UPDATE_IMAGE", update.DefaultImage),
		Service: env("SP_PANEL_SERVICE", "simplepanel"),
		Version: version,
		DataDir: dataDir,
		APIBase: env("SP_UPDATE_API", ""), // GitHub API; for testing
	}, st, dc, notifier, log)
	updater.Run(ctx)
	srv.UseUpdater(updater)

	// Old build images, images of deleted apps, untagged leftovers and
	// build cache: removed daily, never volumes.
	cleaner := cleanup.New(cleanup.Config{PanelRepo: env("SP_UPDATE_IMAGE", update.DefaultImage), DiskPath: dataDir}, st, dc, log)
	cleaner.Start(ctx)
	srv.UseCleanup(cleaner)

	// Not fatal: the panel works without it, only simplepanel-recover doesn't.
	if err := srv.ServeRecovery(ctx, filepath.Join(dataDir, "recover.sock"), hostProc()); err != nil {
		log.Warn("owner recovery is unavailable", "err", err)
	}

	hs := &http.Server{
		Addr:              listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("SimplePanel listening", "addr", listen, "version", version)
		errc <- hs.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Shutdown doesn't know about WebSockets: end the shells first, so
		// none is left running in a container.
		srv.CloseTerminals(sctx)
		_ = hs.Shutdown(sctx)
	}
	return nil
}

// watchDocker sends a notification when Docker has stopped answering for a
// minute, and another once it has answered again for a minute. Short
// hiccups stay quiet, and a daemon that keeps dropping out and coming back
// still counts as down.
func watchDocker(dc *docker.Client, n *notify.Notifier) {
	var mu sync.Mutex
	var down, stable *time.Timer // down: first failure +1 min; stable: recovery +1 min
	sent := false
	var fire func()
	fire = func() {
		mu.Lock()
		defer mu.Unlock()
		down = nil
		if sent {
			return
		}
		if dc.Health().OK {
			if stable != nil { // back, but not for long yet: look again shortly
				down = time.AfterFunc(30*time.Second, fire)
			}
			return
		}
		sent = true
		n.Send(notify.Event{Type: notify.DockerDown, Level: "error", Title: "Docker is not responding",
			Message: "SimplePanel can't reach Docker on this server (" + dc.Health().Error + "). Apps may still be running. " +
				"This often means the server ran out of memory; SimplePanel keeps retrying and tells you when Docker answers again.",
			Link: "/#/settings/monitoring"})
	}
	dc.OnHealthChange(func(h docker.Health) {
		mu.Lock()
		defer mu.Unlock()
		if !h.OK {
			if stable != nil {
				stable.Stop()
				stable = nil
			}
			if down == nil && !sent {
				down = time.AfterFunc(time.Minute, fire)
			}
			return
		}
		if (down == nil && !sent) || stable != nil {
			return
		}
		stable = time.AfterFunc(time.Minute, func() {
			mu.Lock()
			defer mu.Unlock()
			stable = nil
			if !dc.Health().OK {
				return
			}
			if down != nil {
				down.Stop()
				down = nil
			}
			if sent {
				sent = false
				n.Send(notify.Event{Type: notify.DockerRecovered, Level: "success", Title: "Docker is responding again",
					Message: "SimplePanel is connected to Docker again.", Link: "/#/"})
			}
		})
	})
}

// runPublicProxy runs the TCP proxy that makes a database reachable from
// the internet. SimplePanel starts it as a separate Swarm service from its
// own image; see internal/publicproxy.
func runPublicProxy() {
	cfg, err := publicproxy.ConfigFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "public-proxy:", err)
		os.Exit(2)
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "public-proxy:", err)
		os.Exit(1)
	}
	if err := publicproxy.New(cfg).Serve(ln); err != nil {
		fmt.Fprintln(os.Stderr, "public-proxy:", err)
		os.Exit(1)
	}
}

// hostProc is the host's /proc when the installer mounted it in.
func hostProc() string {
	if v := os.Getenv("SP_PROC_DIR"); v != "" {
		return v
	}
	if _, err := os.Stat("/host/proc/1/net/tcp"); err == nil {
		return "/host/proc"
	}
	return ""
}

// sameRepoURL compares two HTTPS clone URLs, ignoring case and a ".git"
// suffix.
func sameRepoURL(a, b string) bool {
	norm := func(s string) string {
		return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "/"), ".git")
	}
	return a != "" && norm(a) == norm(b)
}
