package deploy

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

func targets(spec docker.ServiceSpec) []string {
	var out []string
	for _, n := range spec.TaskTemplate.Networks {
		out = append(out, n.Target)
	}
	return out
}

// No service may join a network that another project's services are on.
func TestServiceSpecNetworksStayInProject(t *testing.T) {
	m := &Manager{cfg: Config{Network: "simplepanel"}}
	app := &store.App{ID: 1, ProjectName: "shop", Name: "api", Kind: "app", Replicas: 1}
	spec, err := m.ServiceSpec(app, "nginx")
	if err != nil {
		t.Fatal(err)
	}
	if got := targets(spec); len(got) != 2 || got[0] != "sp_shop" || got[1] != "sp_shop_web" {
		t.Fatalf("app networks: %v", got)
	}
	if a := spec.TaskTemplate.Networks[0].Aliases; len(a) != 1 || a[0] != "api" {
		t.Fatalf("short name alias: %v", a)
	}
	db := &store.App{ID: 2, ProjectName: "shop", Name: "db", Kind: "postgres", Replicas: 1}
	spec, _ = m.ServiceSpec(db, "postgres")
	if got := targets(spec); len(got) != 1 || got[0] != "sp_shop" {
		t.Fatalf("database networks: %v", got)
	}
	// "a" + "_web" can't be another project's private network, because
	// project names have no "_".
	if ValidName("shop_web") == nil {
		t.Fatal("project names must not contain _")
	}
}

func TestMoveNetworks(t *testing.T) {
	shared := &docker.Network{ID: "sharedid", Name: "simplepanel"}
	edge := &docker.Network{ID: "edgeid", Name: "sp_shop_web"}
	raw := json.RawMessage(`{"Name":"shop_api","Labels":{"x":"y"},"TaskTemplate":{"ContainerSpec":{"Image":"nginx","Isolation":"default"},` +
		`"Networks":[{"Target":"projid","Aliases":["api"]},{"Target":"sharedid"}],"ForceUpdate":3},"Mode":{"Replicated":{"Replicas":2}}}`)
	out, changed, err := moveNetworks(raw, shared, edge, false)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	var spec map[string]any
	_ = json.Unmarshal(out, &spec)
	tt := spec["TaskTemplate"].(map[string]any)
	nets := tt["Networks"].([]any)
	if len(nets) != 2 || nets[0].(map[string]any)["Target"] != "projid" || nets[1].(map[string]any)["Target"] != "edgeid" {
		t.Fatalf("networks: %v", nets)
	}
	if nets[0].(map[string]any)["Aliases"].([]any)[0] != "api" {
		t.Fatal("alias lost")
	}
	// Fields SimplePanel doesn't model survive.
	if tt["ContainerSpec"].(map[string]any)["Isolation"] != "default" || tt["ForceUpdate"].(float64) != 3 {
		t.Fatalf("spec changed: %s", out)
	}
	// Already moved: nothing to do.
	if _, changed, _ := moveNetworks(out, shared, edge, false); changed {
		t.Fatal("second move should be a no-op")
	}
	// On both: drop the shared one, don't add the edge twice.
	both := json.RawMessage(`{"TaskTemplate":{"Networks":[{"Target":"edgeid"},{"Target":"simplepanel"}]}}`)
	out, changed, _ = moveNetworks(both, shared, edge, false)
	_ = json.Unmarshal(out, &spec)
	if n := spec["TaskTemplate"].(map[string]any)["Networks"].([]any); !changed || len(n) != 1 {
		t.Fatalf("both: %s", out)
	}
	// First step for a project's first app: join the edge, keep shared.
	out, changed, _ = moveNetworks(raw, shared, edge, true)
	_ = json.Unmarshal(out, &spec)
	if n := spec["TaskTemplate"].(map[string]any)["Networks"].([]any); !changed || len(n) != 3 {
		t.Fatalf("keep shared: %s", out)
	}
}

func TestEdgeSubnet(t *testing.T) {
	nets := func(subnets ...string) []docker.Network {
		var out []docker.Network
		for _, s := range subnets {
			n := docker.Network{}
			n.IPAM.Config = []docker.IPAMConfig{{Subnet: s}}
			out = append(out, n)
		}
		return out
	}
	c, err := edgeSubnet(DefaultEdgePool, nets("10.0.0.0/24", "172.17.0.0/16"))
	if err != nil || c.Subnet != "10.250.0.0/24" || c.IPRange != "10.250.0.128/25" {
		t.Fatalf("%+v %v", c, err)
	}
	c, _ = edgeSubnet(DefaultEdgePool, nets("10.250.0.0/24", "10.250.1.0/24"))
	if c.Subnet != "10.250.2.0/24" {
		t.Fatalf("skip used: %+v", c)
	}
	// Past x.x.255.0 into the next /16 of the pool.
	var used []string
	for i := 0; i < 256; i++ {
		used = append(used, "10.250."+strconv.Itoa(i)+".0/24")
	}
	c, _ = edgeSubnet(DefaultEdgePool, nets(used...))
	if c.Subnet != "10.251.0.0/24" {
		t.Fatalf("next /16: %+v", c)
	}
	// A wide network overlapping the whole pool leaves nothing.
	if _, err := edgeSubnet(DefaultEdgePool, nets("10.0.0.0/8")); err == nil {
		t.Fatal("full pool should fail")
	}
}

func TestProxyIP(t *testing.T) {
	n := docker.Network{}
	n.IPAM.Config = []docker.IPAMConfig{{Subnet: "10.250.7.0/24", IPRange: "10.250.7.128/25"}}
	if proxyIP(n, 0) != "10.250.7.2" || proxyIP(n, 1) != "10.250.7.3" {
		t.Fatal(proxyIP(n, 0), proxyIP(n, 1))
	}
	if proxyIP(docker.Network{}, 0) != "" {
		t.Fatal("no reserved range: let Docker pick")
	}
}
