package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
)

// Networks
//
// Every project has two overlay networks, and nothing else shares them:
//
//   - sp_<project> (ProjectNetwork): the project's private network. All of
//     the project's apps and databases join it, under their short names.
//   - sp_<project>_web (EdgeNetwork): the project's apps (not databases)
//     and the reverse proxy, so domains reach the apps.
//
// The proxy is attached to each edge network live (docker network connect)
// rather than through its Swarm spec: changing the spec would restart the
// proxy, and every site on the server would drop for a moment each time a
// project is created. WatchProxyNetworks re-attaches a proxy container that
// Swarm restarted. Apps no longer join the shared "simplepanel" network
// (which the panel and the proxy keep using), so a service in one project
// can't reach any service of another project, or the panel, from inside.

// EdgeNetwork is the network a project's apps share with the reverse proxy.
// Project names can't contain "_", so it never clashes with another
// project's ProjectNetwork.
func EdgeNetwork(project string) string { return "sp_" + project + "_web" }

// edgeLabel marks edge networks, so the proxy can find them all.
const edgeLabel = "simplepanel.edge"

// Addresses on edge networks. Swarm doesn't know about a container that
// joins its network with docker network connect, so it could give the
// proxy's address to a new app task, which then fails to start ("Address
// already in use"). So each edge network gets its own /24 from
// DefaultEdgePool: Swarm hands out only the upper half (.128-.254) to
// tasks, and the proxy takes fixed addresses from the lower half (.2 up).
const DefaultEdgePool = "10.250.0.0/15"

// edgeSubnet picks the first /24 in pool that overlaps no existing network.
func edgeSubnet(pool string, existing []docker.Network) (docker.IPAMConfig, error) {
	p, err := netip.ParsePrefix(pool)
	if err != nil || !p.Addr().Is4() || p.Bits() > 24 {
		return docker.IPAMConfig{}, fmt.Errorf("bad edge network pool %q", pool)
	}
	var used []netip.Prefix
	for _, n := range existing {
		for _, c := range n.IPAM.Config {
			if u, err := netip.ParsePrefix(c.Subnet); err == nil {
				used = append(used, u.Masked())
			}
		}
	}
	p = p.Masked()
	for a := p.Addr(); p.Contains(a); {
		cand := netip.PrefixFrom(a, 24)
		if !slices.ContainsFunc(used, cand.Overlaps) {
			b := a.As4()
			b[3] = 128
			return docker.IPAMConfig{Subnet: cand.String(), IPRange: netip.PrefixFrom(netip.AddrFrom4(b), 25).String()}, nil
		}
		b := a.As4()
		if b[2] == 255 {
			b[1]++
		}
		b[2]++
		a = netip.AddrFrom4(b)
	}
	return docker.IPAMConfig{}, fmt.Errorf("no free address range left in %s", pool)
}

// proxyIP is the fixed address of the i-th proxy container on edge network
// n, or "" when n has no reserved lower half (Docker then picks).
func proxyIP(n docker.Network, i int) string {
	for _, c := range n.IPAM.Config {
		sub, err1 := netip.ParsePrefix(c.Subnet)
		rng, err2 := netip.ParsePrefix(c.IPRange)
		if err1 != nil || err2 != nil || !sub.Addr().Is4() {
			continue
		}
		b := sub.Masked().Addr().As4()
		b[3] += byte(2 + i)
		ip := netip.AddrFrom4(b)
		if i < 64 && sub.Contains(ip) && !rng.Contains(ip) {
			return ip.String()
		}
	}
	return ""
}

// ensureEdge creates project's edge network if it doesn't exist.
func (m *Manager) ensureEdge(ctx context.Context, project string) error {
	if ok, err := m.docker.NetworkExists(ctx, EdgeNetwork(project)); err != nil || ok {
		return err
	}
	all, err := m.docker.Networks(ctx)
	if err != nil {
		return err
	}
	ipam, err := edgeSubnet(orDefault(m.cfg.EdgePool, DefaultEdgePool), all)
	if err != nil {
		return err
	}
	labels := map[string]string{"simplepanel.managed": "true", "simplepanel.project": project, edgeLabel: "true"}
	return m.docker.NetworkCreate(ctx, EdgeNetwork(project), labels, true, []docker.IPAMConfig{ipam})
}

func (m *Manager) proxyService() string { return orDefault(m.cfg.ProxySvc, "simplepanel-traefik") }

// ensureNetworks creates project's private network and, with edge, its edge
// network, and attaches the proxy to the edge network where it can already
// (see attachProxy).
func (m *Manager) ensureNetworks(ctx context.Context, project string, edge bool) error {
	m.netMu.Lock()
	defer m.netMu.Unlock()
	labels := map[string]string{"simplepanel.managed": "true", "simplepanel.project": project}
	if err := m.docker.NetworkEnsure(ctx, ProjectNetwork(project), labels, false); err != nil {
		return fmt.Errorf("create project network: %w", err)
	}
	if !edge {
		return nil
	}
	if err := m.ensureEdge(ctx, project); err != nil {
		return fmt.Errorf("create project web network: %w", err)
	}
	if _, err := m.connectProxy(ctx, EdgeNetwork(project)); err != nil {
		return fmt.Errorf("connect the proxy to the project: %w", err)
	}
	return nil
}

// attachWait is how long attachProxy waits for a project's network to come
// up on this server.
var attachWait = 30 * time.Second

// attachProxy attaches the proxy to project's edge network once one of the
// project's apps runs on it. Docker can only attach a Swarm-managed
// container (the proxy) to a network that is already in use on the server,
// so right after the project's first app is created this waits for its
// task to start.
func (m *Manager) attachProxy(ctx context.Context, project string) error {
	deadline := time.Now().Add(attachWait)
	for {
		m.netMu.Lock()
		pending, err := m.connectProxy(ctx, EdgeNetwork(project))
		m.netMu.Unlock()
		if err != nil || len(pending) == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the proxy could not join %s yet; it will retry", EdgeNetwork(project))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// proxyContainers lists the proxy's running containers on this server.
func (m *Manager) proxyContainers(ctx context.Context) ([]docker.NetContainer, error) {
	return m.docker.ContainersByLabel(ctx, "com.docker.swarm.service.name="+m.proxyService())
}

// connectProxy attaches every running proxy container to edge network
// name. It returns the network as pending when it isn't up on this server
// yet (no task uses it here), which Docker refuses for now. A proxy that
// isn't running is not an error: WatchProxyNetworks attaches it when it
// starts.
func (m *Manager) connectProxy(ctx context.Context, name string) ([]string, error) {
	cs, err := m.proxyContainers(ctx)
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	n, err := m.docker.NetworkInspect(ctx, name)
	if err != nil {
		return nil, err
	}
	return m.connectContainers(ctx, cs, []docker.Network{*n})
}

func (m *Manager) connectContainers(ctx context.Context, cs []docker.NetContainer, networks []docker.Network) ([]string, error) {
	var errs []error
	var pending []string
	slices.SortFunc(cs, func(a, b docker.NetContainer) int { return strings.Compare(a.ID, b.ID) })
	for i, c := range cs {
		for _, n := range networks {
			if _, ok := c.Networks[n.Name]; ok {
				continue
			}
			err := m.docker.NetworkConnect(ctx, n.Name, c.ID, proxyIP(n, i))
			switch {
			case errors.Is(err, docker.ErrNotFound):
				if !slices.Contains(pending, n.Name) {
					pending = append(pending, n.Name)
				}
			case err != nil:
				errs = append(errs, fmt.Errorf("%s: %w", n.Name, err))
			default:
				m.log.Info("proxy attached to project network", "network", n.Name)
			}
		}
	}
	return pending, errors.Join(errs...)
}

// SyncProxyNetworks attaches the proxy to every project's edge network.
func (m *Manager) SyncProxyNetworks(ctx context.Context) error {
	cs, err := m.proxyContainers(ctx)
	if err != nil || len(cs) == 0 {
		return err
	}
	_, err = m.syncProxy(ctx, cs)
	return err
}

func (m *Manager) syncProxy(ctx context.Context, cs []docker.NetContainer) ([]string, error) {
	nets, err := m.docker.NetworksByLabel(ctx, edgeLabel+"=true")
	if err != nil {
		return nil, err
	}
	m.netMu.Lock() // not while a project's network is being created or removed
	defer m.netMu.Unlock()
	return m.connectContainers(ctx, cs, nets)
}

// How often WatchProxyNetworks looks for a restarted proxy, how often it
// syncs anyway, and for how long after the proxy starts it keeps retrying
// networks that aren't up yet (after a reboot the proxy may start before
// the apps).
var (
	proxyWatchEvery  = 2 * time.Second
	proxyResyncEvery = time.Minute
	proxyStartWindow = 5 * time.Minute
)

// WatchProxyNetworks keeps the proxy attached to every edge network: when
// Swarm restarts the proxy (a crash, a reboot, an update), the new
// container starts with only the networks in its spec. It costs one Docker
// call per tick while nothing changes.
func (m *Manager) WatchProxyNetworks(ctx context.Context) {
	go func() {
		seen := map[string]bool{} // proxy containers synced at least once
		var last, startedAt time.Time
		retry := false // some networks weren't up yet
		t := time.NewTicker(proxyWatchEvery)
		defer t.Stop()
		for {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			cs, err := m.proxyContainers(cctx)
			if err == nil && len(cs) > 0 {
				now := time.Now()
				fresh := now.Sub(last) > proxyResyncEvery || (retry && now.Sub(startedAt) < proxyStartWindow)
				for _, c := range cs {
					if !seen[c.ID] {
						fresh, startedAt = true, now
					}
				}
				if fresh {
					pending, err := m.syncProxy(cctx, cs)
					if err != nil {
						m.log.Warn("attaching the proxy to project networks", "err", err)
					} else {
						last, retry = now, len(pending) > 0
						seen = map[string]bool{}
						for _, c := range cs {
							seen[c.ID] = true
						}
					}
				}
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// removeProjectNetworks detaches the proxy from project's edge network and
// deletes both of its networks.
func (m *Manager) removeProjectNetworks(ctx context.Context, project string) error {
	m.netMu.Lock()
	defer m.netMu.Unlock()
	if cs, err := m.proxyContainers(ctx); err == nil {
		for _, c := range cs {
			if _, ok := c.Networks[EdgeNetwork(project)]; ok {
				_ = m.docker.NetworkDisconnect(ctx, EdgeNetwork(project), c.ID)
			}
		}
	}
	return errors.Join(
		m.docker.NetworkRemove(ctx, EdgeNetwork(project)),
		m.docker.NetworkRemove(ctx, ProjectNetwork(project)),
	)
}

// migrateWait is how long MigrateNetworks waits for one service to move.
var migrateWait = 3 * time.Minute

// MigrateNetworks moves apps deployed before projects were isolated off the
// shared network and onto their project's edge network. It changes nothing
// else in the service (an app's undeployed settings stay undeployed), and
// moves one app at a time with Swarm's start-first update, so sites stay up
// and a small server never runs more than one extra copy of an app.
func (m *Manager) MigrateNetworks(ctx context.Context) {
	if m.cfg.Network == "" {
		return
	}
	shared, err := m.docker.NetworkInspect(ctx, m.cfg.Network)
	if err != nil {
		if !errors.Is(err, docker.ErrNotFound) {
			m.log.Warn("network migration: shared network", "err", err)
		}
		return
	}
	svcs, err := m.docker.ServicesByLabel(ctx, "simplepanel.app")
	if err != nil {
		m.log.Warn("network migration: list services", "err", err)
		return
	}
	for _, s := range svcs {
		if !onNetwork(s.Spec.TaskTemplate.Networks, shared) {
			continue
		}
		if err := m.migrateService(ctx, s.Spec.Name, s.Spec.Labels, shared); err != nil {
			m.log.Warn("network migration", "service", s.Spec.Name, "err", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func onNetwork(nets []docker.NetworkAttach, n *docker.Network) bool {
	return slices.ContainsFunc(nets, func(a docker.NetworkAttach) bool { return a.Target == n.ID || a.Target == n.Name })
}

func (m *Manager) migrateService(ctx context.Context, name string, labels map[string]string, shared *docker.Network) error {
	project := labels["simplepanel.project"]
	if ValidName(project) != nil {
		return fmt.Errorf("no project label")
	}
	if id, err := strconv.ParseInt(labels["simplepanel.app"], 10, 64); err == nil {
		lock := m.lockApp(id) // not while the app deploys
		lock.Lock()
		defer lock.Unlock()
	}
	if err := m.ensureNetworks(ctx, project, true); err != nil {
		return err
	}
	edge, err := m.docker.NetworkInspect(ctx, EdgeNetwork(project))
	if err != nil {
		return err
	}
	defer m.InvalidateStatus()
	// The proxy must reach the app over the edge network before the app
	// leaves the shared one. The proxy can only join the edge network once
	// a task uses it on this server, so the project's first app first joins
	// both networks (a rolling update; the proxy still uses the shared
	// one), then the proxy joins, then the app leaves the shared network.
	if pending, err := m.connectProxy(ctx, edge.Name); err != nil {
		return err
	} else if len(pending) > 0 {
		m.log.Info("adding app to its project's own network", "service", name)
		if err := m.updateNetworks(ctx, name, shared, edge, true); err != nil {
			return err
		}
		if err := m.attachProxy(ctx, project); err != nil {
			return err
		}
	}
	m.log.Info("moving app off the shared network", "service", name)
	return m.updateNetworks(ctx, name, shared, edge, false)
}

// updateNetworks adds edge to service name and, unless keepShared, removes
// shared, then waits for the rolling update to finish.
func (m *Manager) updateNetworks(ctx context.Context, name string, shared, edge *docker.Network, keepShared bool) error {
	raw, err := m.docker.ServiceInspectRaw(ctx, name)
	if err != nil {
		return err
	}
	spec, changed, err := moveNetworks(raw.Spec, shared, edge, keepShared)
	if err != nil || !changed {
		return err
	}
	if err := m.docker.ServiceUpdateRaw(ctx, raw.ID, raw.Version.Index, spec); err != nil {
		return err
	}
	deadline := time.Now().Add(migrateWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		s, err := m.docker.ServiceInspect(ctx, name)
		if err != nil {
			return err
		}
		if s.UpdateStatus != nil && s.UpdateStatus.State != "updating" && s.UpdateStatus.State != "rollback_started" {
			if s.UpdateStatus.State != "completed" {
				return fmt.Errorf("update %s: %s", s.UpdateStatus.State, s.UpdateStatus.Message)
			}
			return nil
		}
	}
	return errors.New("still updating; carrying on with the next app")
}

// moveNetworks adds edge to a raw service spec and, unless keepShared,
// removes shared, keeping every other field as Docker returned it.
func moveNetworks(raw json.RawMessage, shared, edge *docker.Network, keepShared bool) (json.RawMessage, bool, error) {
	var spec map[string]any
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, false, err
	}
	tt, _ := spec["TaskTemplate"].(map[string]any)
	if tt == nil {
		return nil, false, errors.New("service has no task template")
	}
	nets, _ := tt["Networks"].([]any)
	var out []any
	changed, hasEdge := false, false
	for _, n := range nets {
		a, _ := n.(map[string]any)
		target, _ := a["Target"].(string)
		switch target {
		case shared.ID, shared.Name:
			if !keepShared {
				changed = true
				continue
			}
		case edge.ID, edge.Name:
			hasEdge = true
		}
		out = append(out, n)
	}
	if !hasEdge {
		out = append(out, map[string]any{"Target": edge.ID})
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	tt["Networks"] = out
	b, err := json.Marshal(spec)
	return b, true, err
}
