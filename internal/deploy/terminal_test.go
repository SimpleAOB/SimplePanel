package deploy

import (
	"encoding/json"
	"testing"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

func TestSplitPID(t *testing.T) {
	if pid, rest, ok := splitPID([]byte("\x1e42\x1e/ # ")); !ok || pid != 42 || string(rest) != "/ # " {
		t.Fatalf("got %d %q %v", pid, rest, ok)
	}
	// "0", "-1" and "1" would signal whole process groups or the app itself.
	for _, s := range []string{"", "\x1e", "\x1e4", "OCI runtime exec failed", "\x1e\x1e", "\x1e0\x1e", "\x1e-1\x1e", "\x1e1\x1e", "\x1e2;x\x1e"} {
		if _, _, ok := splitPID([]byte(s)); ok {
			t.Errorf("%q was accepted", s)
		}
	}
}

func TestCheckTerminalTarget(t *testing.T) {
	app := &store.App{ProjectName: "shop", Name: "web"}
	for _, c := range []struct {
		name, json string
		ok         bool
	}{
		{"own container", `{"State":{"Running":true},"Config":{"Labels":{"com.docker.swarm.service.name":"shop_web"}},"Mounts":[{"Type":"volume","Source":"/var/lib/docker/volumes/x/_data"}]}`, true},
		{"the panel", `{"State":{"Running":true},"Config":{"Labels":{"com.docker.swarm.service.name":"simplepanel"}}}`, false},
		{"no labels", `{"State":{"Running":true}}`, false},
		{"stopped", `{"State":{"Running":false},"Config":{"Labels":{"com.docker.swarm.service.name":"shop_web"}}}`, false},
		{"Docker socket", `{"State":{"Running":true},"Config":{"Labels":{"com.docker.swarm.service.name":"shop_web"}},"Mounts":[{"Type":"bind","Source":"/var/run/docker.sock"}]}`, false},
		{"privileged", `{"State":{"Running":true},"Config":{"Labels":{"com.docker.swarm.service.name":"shop_web"}},"HostConfig":{"Privileged":true}}`, false},
		{"host processes", `{"State":{"Running":true},"Config":{"Labels":{"com.docker.swarm.service.name":"shop_web"}},"HostConfig":{"PidMode":"host"}}`, false},
	} {
		var g docker.ContainerGuard
		if err := json.Unmarshal([]byte(c.json), &g); err != nil {
			t.Fatal(err)
		}
		if err := checkTerminalTarget(&g, app); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
