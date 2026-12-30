package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/SimpleAOB/SimplePanel/internal/deploy"
	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// fakeShell is a Docker daemon with one running container whose "shell"
// echoes what is typed.
type fakeShell struct {
	mu      sync.Mutex
	running bool
	kills   []string
	user    string
}

func (f *fakeShell) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path[strings.Index(r.URL.Path[1:], "/")+1:] // without /v1.xx
	switch {
	case p == "/tasks":
		io.WriteString(w, `[{"ID":"task1","Slot":1,"DesiredState":"running","Status":{"State":"running","ContainerStatus":{"ContainerID":"c1"}}}]`)
	case p == "/containers/c1/json":
		io.WriteString(w, `{"State":{"Running":true},"Config":{"Labels":{"com.docker.swarm.service.name":"alpha_web"}}}`)
	case p == "/containers/c1/exec":
		var in struct {
			Tty  bool
			User string
			Cmd  []string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		id := "shell"
		if in.Tty {
			f.user = in.User
		} else {
			id = "kill"
			f.kills = append(f.kills, in.Cmd[len(in.Cmd)-1])
			f.running = false
		}
		fmt.Fprintf(w, `{"Id":%q}`, id)
	case p == "/exec/shell/start":
		f.mu.Lock()
		f.running = true
		f.mu.Unlock()
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n\x1e42\x1e$ ")
		_, _ = io.Copy(c, bufio.NewReader(rw))
	case p == "/exec/shell/json":
		f.mu.Lock()
		defer f.mu.Unlock()
		fmt.Fprintf(w, `{"Running":%v,"ExitCode":0}`, f.running)
	case p == "/exec/kill/json":
		io.WriteString(w, `{"Running":false,"ExitCode":0}`)
	}
}

type termFixture struct {
	t      *testing.T
	ts     *httptest.Server
	srv    *Server
	docker *fakeShell
	owner  *http.Client
	app    string
}

func newTermFixture(t *testing.T) *termFixture {
	old := termRecheck
	termRecheck = 20 * time.Millisecond
	dir, err := os.MkdirTemp("", "sp") // short, for the socket's path
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	f := &termFixture{t: t, docker: &fakeShell{}}
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ds := &httptest.Server{Listener: ln, Config: &http.Server{Handler: f.docker}}
	ds.Start()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dc := docker.New(filepath.Join(dir, "d.sock"))
	dm := deploy.NewManager(deploy.Config{Network: "simplepanel", ProxyDir: t.TempDir(), WorkDir: t.TempDir()}, st, dc, log)
	f.srv = New(st, dc, dm, fstest.MapFS{"index.html": {Data: []byte("ui")}}, log, "test")
	f.ts = httptest.NewServer(f.srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		f.srv.CloseTerminals(ctx)
		cancel()
		f.ts.Close()
		ds.Close()
		st.Close()
		os.RemoveAll(dir)
		termRecheck = old
	})
	jar, _ := cookiejar.New(nil)
	f.owner = &http.Client{Jar: jar}
	f.must(f.owner, "POST", "/setup", `{"username":"boss","password":"longenough1"}`, 201)
	f.must(f.owner, "POST", "/projects", `{"name":"alpha"}`, 201)
	var app struct{ ID int64 }
	_ = json.Unmarshal([]byte(f.must(f.owner, "POST", "/projects/1/apps", `{"name":"web","source":"image","image":"nginx:1.27"}`, 201)), &app)
	f.app = "/apps/" + itoa(app.ID)
	return f
}

func (f *termFixture) must(c *http.Client, method, path, body string, want int) string {
	f.t.Helper()
	code, b := call(f.t, c, method, f.ts.URL+"/api"+path, body, true)
	if code != want {
		f.t.Fatalf("%s %s: got %d want %d: %s", method, path, code, want, b)
	}
	return b
}

func (f *termFixture) dial(c *http.Client, origin, query string) (*websocket.Conn, int) {
	f.t.Helper()
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	conn, res, err := websocket.Dial(f.t.Context(), f.ts.URL+"/api"+f.app+"/terminal/ws"+query, &websocket.DialOptions{HTTPClient: c, HTTPHeader: h})
	if err != nil {
		if res == nil {
			f.t.Fatal(err)
		}
		return nil, res.StatusCode
	}
	f.t.Cleanup(func() { conn.CloseNow() })
	return conn, res.StatusCode
}

// until reads until a message contains want and returns everything read.
func until(t *testing.T, conn *websocket.Conn, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var all strings.Builder
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v (got %q)", want, err, all.String())
		}
		all.Write(b)
		if strings.Contains(all.String(), want) {
			return all.String()
		}
	}
}

func (f *termFixture) invite(name, body string) *http.Client {
	f.t.Helper()
	var inv struct{ InvitePath string }
	_ = json.Unmarshal([]byte(f.must(f.owner, "POST", "/users", body, 201)), &inv)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	f.must(c, "POST", "/invite/"+strings.TrimPrefix(inv.InvitePath, "/#/invite/"), `{"password":"`+name+`-password-1"}`, 200)
	return c
}

func TestTerminalSession(t *testing.T) {
	f := newTermFixture(t)
	conn, code := f.dial(f.owner, f.ts.URL, "?root=1")
	if conn == nil {
		t.Fatalf("dial: %d", code)
	}
	if out := until(t, conn, "$ "); strings.Contains(out, "42") || !strings.Contains(out, `"ready"`) {
		t.Fatalf("the process ID leaked or no ready message: %q", out)
	}
	if f.docker.user != "0" {
		t.Fatalf("user %q", f.docker.user)
	}
	_ = conn.Write(t.Context(), websocket.MessageBinary, []byte("echo hi"))
	until(t, conn, "echo hi")

	// Signing out ends it, and the shell in the container with it.
	f.must(f.owner, "POST", "/logout", "", 200)
	until(t, conn, `"denied"`)
	f.docker.mu.Lock()
	if len(f.docker.kills) != 1 || f.docker.kills[0] != "kill -HUP 42" {
		t.Fatalf("kills: %q", f.docker.kills)
	}
	f.docker.mu.Unlock()

	f.must(f.owner, "POST", "/login", `{"username":"boss","password":"longenough1"}`, 200)
	for i := 0; ; i++ { // the close is logged just after the browser is told
		b := f.must(f.owner, "GET", "/audit", "", 200)
		if strings.Contains(b, "open terminal") && strings.Contains(b, "close terminal") {
			if strings.Contains(b, "echo hi") {
				t.Fatal("what was typed is in the activity log")
			}
			break
		}
		if i > 50 {
			t.Fatalf("activity: %s", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTerminalOrigin(t *testing.T) {
	f := newTermFixture(t)
	u, _ := url.Parse(f.ts.URL)
	for _, o := range []string{"", "null", "https://evil.example", "http://app." + u.Host, "http://" + u.Hostname(), "ftp://" + u.Host} {
		if conn, code := f.dial(f.owner, o, ""); conn != nil || code != 403 {
			t.Errorf("origin %q: %d", o, code)
		}
	}
	if conn, code := f.dial(http.DefaultClient, f.ts.URL, ""); conn != nil || code != 401 {
		t.Errorf("signed out: %d", code)
	}
}

// Behind Traefik on HTTPS the cookie is the __Host- one and WebSocket
// requests arrive with X-Forwarded-Proto "wss" rather than "https".
func TestTerminalBehindHTTPS(t *testing.T) {
	f := newTermFixture(t)
	req, _ := http.NewRequest("POST", f.ts.URL+"/api/login", strings.NewReader(`{"username":"boss","password":"longenough1"}`))
	req.Header.Set(csrfHeader, "1")
	req.Header.Set("X-Forwarded-Proto", "https")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if len(res.Cookies()) != 1 || res.Cookies()[0].Name != "__Host-"+sessionCookie {
		t.Fatalf("cookies: %v", res.Cookies())
	}
	h := http.Header{"X-Forwarded-Proto": {"wss"}, "Cookie": {res.Cookies()[0].Name + "=" + res.Cookies()[0].Value}}
	u := f.ts.URL + "/api" + f.app + "/terminal/ws"
	h.Set("Origin", f.ts.URL) // http:// page, HTTPS panel
	if _, _, err := websocket.Dial(t.Context(), u, &websocket.DialOptions{HTTPHeader: h}); err == nil {
		t.Fatal("an http:// origin was accepted")
	}
	h.Set("Origin", strings.Replace(f.ts.URL, "http://", "https://", 1))
	conn, _, err := websocket.Dial(t.Context(), u, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	until(t, conn, "$ ")
}

func TestWebSocketCountsAsHTTPS(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-Proto", "wss")
	r.RemoteAddr = "10.0.1.5:1234" // Traefik
	if !viaProxyHTTPS(r) {
		t.Error("the HTTPS-only setting would block terminals")
	}
	r.RemoteAddr = "203.0.113.9:1234" // a visitor sending the header
	if viaProxyHTTPS(r) {
		t.Error("the header was trusted from a visitor")
	}
}

func TestTerminalPermission(t *testing.T) {
	f := newTermFixture(t)
	dev := f.invite("dev", `{"username":"dev","role":"developer","allProjects":true}`)
	viewer := f.invite("viewer", `{"username":"viewer","role":"viewer","allProjects":true,"terminal":true}`)
	outsider := f.invite("outsider", `{"username":"outsider","role":"viewer","access":{"1":"viewer"},"terminal":true}`)
	for name, c := range map[string]*http.Client{"developer without the permission": dev, "viewer": viewer, "project viewer": outsider} {
		if conn, code := f.dial(c, f.ts.URL, ""); conn != nil || code != 403 {
			t.Errorf("%s: %d", name, code)
		}
		f.must(c, "GET", f.app+"/terminal", "", 403)
		if b := f.must(c, "GET", f.app, "", 200); !strings.Contains(b, `"canTerminal":false`) {
			t.Errorf("%s: canTerminal", name)
		}
	}
	// The permission can be stored for a viewer only through a project.
	if b := f.must(viewer, "GET", "/me", "", 200); !strings.Contains(b, `"terminal":false`) {
		t.Errorf("viewer: %s", b)
	}

	f.must(f.owner, "PUT", "/users/2", `{"role":"developer","allProjects":true,"terminal":true}`, 200)
	f.must(dev, "GET", f.app+"/terminal", "", 200)
	conn, code := f.dial(dev, f.ts.URL, "")
	if conn == nil {
		t.Fatalf("with the permission: %d", code)
	}
	until(t, conn, "$ ")
	// Taking the permission away ends terminals that are open.
	f.must(f.owner, "PUT", "/users/2", `{"role":"developer","allProjects":true}`, 200)
	until(t, conn, `"denied"`)
}

func TestTerminalRefusesTokens(t *testing.T) {
	f := newTermFixture(t)
	var tk struct{ Secret string }
	_ = json.Unmarshal([]byte(f.must(f.owner, "POST", "/tokens", `{"name":"ci","scope":"full","api":true}`, 201)), &tk)
	for _, p := range []string{"/terminal", "/terminal/ws"} {
		req, _ := http.NewRequest("GET", f.ts.URL+"/api"+f.app+p, nil)
		req.Header.Set("Authorization", "Bearer "+tk.Secret)
		req.Header.Set("Origin", f.ts.URL)
		res, err := f.owner.Do(req) // with the owner's cookie as well
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 403 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
}

func TestTerminalLimitAndShutdown(t *testing.T) {
	f := newTermFixture(t)
	var conns []*websocket.Conn
	for range termMaxPerUser {
		conn, _ := f.dial(f.owner, f.ts.URL, "")
		until(t, conn, "$ ")
		conns = append(conns, conn)
	}
	extra, _ := f.dial(f.owner, f.ts.URL, "")
	until(t, extra, `"limit"`)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go f.srv.CloseTerminals(ctx)
	for _, c := range conns {
		until(t, c, `"shutdown"`)
	}
	late, _ := f.dial(f.owner, f.ts.URL, "")
	until(t, late, "restarting")
}
