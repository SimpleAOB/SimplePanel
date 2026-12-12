package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/SimpleAOB/SimplePanel/internal/deploy"
	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/logship"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

func newLogShipServer(t *testing.T) (string, *http.Client, *store.Store) {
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
	fd := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/info"):
			w.Write([]byte(`{"Name":"vps-1"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"not found"}`))
		}
	})}}
	fd.Start()
	t.Cleanup(fd.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dc := docker.New(sock)
	dm := deploy.NewManager(deploy.Config{Network: "simplepanel", ProxyDir: t.TempDir(), WorkDir: t.TempDir()}, st, dc, log)
	srv := New(st, dc, dm, fstest.MapFS{"index.html": {Data: []byte("ui")}}, log, "test")
	srv.UseLogShipping(logship.New(st, dc, log))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	if code, b := call(t, c, "POST", ts.URL+"/api/setup", `{"username":"admin","password":"longenough1"}`, true); code != 201 {
		t.Fatalf("setup: %d %s", code, b)
	}
	return ts.URL + "/api", c, st
}

func TestLogDestinations(t *testing.T) {
	u, c, st := newLogShipServer(t)
	const secret = "glc_super-secret-key"
	var mu sync.Mutex
	var gotAuth, gotBody string
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/loki/api/v1/push" {
			w.WriteHeader(404)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		if gotAuth != "Bearer "+secret {
			w.WriteHeader(401)
			w.Write([]byte("bad token " + strings.TrimPrefix(gotAuth, "Bearer ")))
			return
		}
		w.WriteHeader(204)
	}))
	defer loki.Close()

	must := func(method, path, body string, want int) string {
		t.Helper()
		code, b := call(t, c, method, u+path, body, true)
		if code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, code, want, b)
		}
		if strings.Contains(b, secret) || strings.Contains(b, "wrong-key") {
			t.Fatalf("%s %s leaked a secret: %s", method, path, b)
		}
		return b
	}
	body := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return string(b)
	}
	base := map[string]any{"name": "Grafana", "kind": "loki", "url": loki.URL, "auth": "bearer", "secret": secret}

	// Test sends a line with the form's settings.
	must("POST", "/log-destinations/test", body(base), 200)
	mu.Lock()
	if !strings.Contains(gotBody, "SimplePanel test message") || !strings.Contains(gotBody, `"host":"vps-1"`) {
		t.Fatalf("test push body: %s", gotBody)
	}
	mu.Unlock()
	bad := map[string]any{"name": "Grafana", "kind": "loki", "url": loki.URL, "auth": "bearer", "secret": "wrong-key"}
	if b := must("POST", "/log-destinations/test", body(bad), 400); !strings.Contains(b, "401") {
		t.Fatalf("failed test should say why: %s", b)
	}

	b := must("POST", "/log-destinations", body(base), 201)
	var created struct {
		ID        int64 `json:"id"`
		HasSecret bool  `json:"hasSecret"`
		AllApps   bool  `json:"allApps"`
		Builds    bool  `json:"builds"`
	}
	json.Unmarshal([]byte(b), &created)
	if created.ID == 0 || !created.HasSecret || !created.AllApps || !created.Builds {
		t.Fatalf("created: %s", b)
	}
	must("GET", "/log-destinations", "", 200)
	must("POST", "/log-destinations", body(base), 409)

	// A blank secret keeps the saved one, but not when the address changes.
	upd := map[string]any{"name": "Grafana", "kind": "loki", "url": loki.URL + "/", "auth": "bearer", "secret": ""}
	must("PUT", "/log-destinations/1", body(upd), 200)
	if d, _ := st.LogDestination(t.Context(), 1); d.Secret != secret {
		t.Fatal("blank secret should keep the saved one")
	}
	upd["url"] = "https://logs.example.com"
	if b := must("PUT", "/log-destinations/1", body(upd), 400); !strings.Contains(b, "again") {
		t.Fatalf("moving the secret to another host should be refused: %s", b)
	}
	upd["url"] = loki.URL
	must("POST", "/log-destinations/test", body(map[string]any{"id": 1, "name": "Grafana", "kind": "loki", "url": loki.URL, "auth": "bearer"}), 200)

	// Validation.
	for _, tc := range []map[string]any{
		{"name": "x", "kind": "loki", "url": "http://logs.example.com", "auth": "basic", "username": "1", "secret": "k"}, // creds over plain http
		{"name": "x", "kind": "loki", "url": "https://u:p@logs.example.com"},
		{"name": "x", "kind": "loki", "url": "ftp://logs.example.com"},
		{"name": "x", "kind": "syslog", "url": "logs.example.com", "protocol": "tls"},
		{"name": "x", "kind": "syslog", "url": "logs.example.com:514", "protocol": "smoke"},
		{"name": "x", "kind": "http", "url": "https://h.example.com", "auth": "header", "header": "Host", "secret": "k"},
		{"name": "x", "kind": "loki", "url": "https://h.example.com", "labels": "bad label=1"},
		{"name": "x", "kind": "loki", "url": "https://h.example.com", "caCert": "not a cert"},
		{"name": "x", "kind": "smoke", "url": "https://h.example.com"},
	} {
		must("POST", "/log-destinations", body(tc), 400)
	}
	// Plain http with a password is fine inside the server (a service name).
	must("POST", "/log-destinations", body(map[string]any{"name": "local", "kind": "loki", "url": "http://loki:3100", "auth": "basic", "username": "u", "secret": "k", "enabled": false}), 201)
	must("POST", "/log-destinations", body(map[string]any{"name": "papertrail", "kind": "syslog", "url": "logs.example.com:6514", "protocol": "tls", "enabled": false}), 201)

	// Per-service opt-in.
	p, _ := st.CreateProject(t.Context(), "shop")
	a := &store.App{ProjectID: p.ID, Name: "web", Source: "image", Image: "nginx", Replicas: 1}
	if err := st.CreateApp(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	must("PUT", "/log-destinations/2", body(map[string]any{"name": "local", "kind": "loki", "url": "http://loki:3100", "auth": "basic", "username": "u", "allApps": false}), 200)
	must("PUT", "/apps/1/log-shipping", `{"destinationId":2,"include":true}`, 200)
	if d, _ := st.LogDestination(t.Context(), 2); len(d.AppIDs) != 1 || d.AppIDs[0] != a.ID || d.Secret != "k" {
		t.Fatalf("opt-in: %+v", d)
	}
	must("PUT", "/apps/1/log-shipping", `{"destinationId":1,"include":true}`, 400) // takes every service already
	if b := must("GET", "/apps/1/log-shipping", "", 200); !strings.Contains(b, `"included":true`) {
		t.Fatalf("app view: %s", b)
	}
	must("PUT", "/apps/1/log-shipping", `{"destinationId":2,"include":false}`, 200)
	must("DELETE", "/log-destinations/2", "", 200)
}
