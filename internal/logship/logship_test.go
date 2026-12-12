package logship

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

func frame(kind byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = kind
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestReadLogStream(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "2026-01-02T03:04:05.123456789Z hello\n"))
	in.Write(frame(2, "2026-01-02T03:04:06Z oops "))
	in.Write(frame(2, "split\n"))
	in.Write(frame(1, "2026-01-02T03:04:07Z no newline"))
	var got []string
	readLogStream(&in, func(stream, line string) { got = append(got, stream+"|"+line) })
	want := []string{"stdout|2026-01-02T03:04:05.123456789Z hello", "stderr|2026-01-02T03:04:06Z oops split", "stdout|2026-01-02T03:04:07Z no newline"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %q", got)
	}
	// TTY containers: raw text.
	got = nil
	readLogStream(strings.NewReader("2026-01-02T03:04:05Z a\r\n2026-01-02T03:04:05Z b\n"), func(stream, line string) { got = append(got, stream+"|"+line) })
	if len(got) != 2 || got[1] != "stdout|2026-01-02T03:04:05Z b" {
		t.Fatalf("tty: %q", got)
	}
	ts, rest := splitTimestamp("2026-01-02T03:04:05.5Z hello world")
	if rest != "hello world" || ts.Nanosecond() != 500000000 {
		t.Fatalf("split: %v %q", ts, rest)
	}
	if ts, rest := splitTimestamp("not a timestamp"); !ts.IsZero() || rest != "not a timestamp" {
		t.Fatal("non-timestamp line should pass through")
	}
}

func sample() Entry {
	return Entry{Time: time.Unix(1700000000, 42), Line: "GET / 200", Stream: "stdout", Source: "app", Project: "shop", Service: "web", Container: "abc123"}
}

func TestEncoders(t *testing.T) {
	e := sample()
	errE := e
	errE.Stream, errE.Line = "stderr", "boom"
	b, _ := encodeLoki([]Entry{e, errE, e}, "vps", [][2]string{{"env", "prod"}})
	var lk struct {
		Streams []struct {
			Stream map[string]string
			Values [][2]string
		}
	}
	json.Unmarshal(b, &lk)
	if len(lk.Streams) != 2 || len(lk.Streams[0].Values) != 2 || lk.Streams[0].Stream["service"] != "web" || lk.Streams[0].Stream["env"] != "prod" ||
		lk.Streams[0].Stream["host"] != "vps" || lk.Streams[0].Values[0][0] != "1700000000000000042" || lk.Streams[1].Stream["stream"] != "stderr" {
		t.Fatalf("loki: %s", b)
	}
	b, _ = encodeOTLP([]Entry{e, errE}, "vps", nil)
	s := string(b)
	for _, want := range []string{`"service.name"`, `"stringValue":"web"`, `"severityNumber":17`, `"severityText":"ERROR"`, `"body":{"stringValue":"GET / 200"}`, `"timeUnixNano":"1700000000000000042"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("otlp missing %s: %s", want, s)
		}
	}
	b, _ = encodeJSON([]Entry{errE}, "vps", [][2]string{{"env", "prod"}, {"message", "no override"}})
	var js []map[string]string
	json.Unmarshal(b, &js)
	if js[0]["message"] != "boom" || js[0]["level"] != "error" || js[0]["env"] != "prod" || js[0]["host"] != "vps" {
		t.Fatalf("json: %s", b)
	}
	m := string(syslogMessage(&errE, "vps 1", 16, 2048))
	if m != "<131>1 2023-11-14T22:13:20.000000Z vps1 shop_web abc123 app - boom" {
		t.Fatalf("syslog: %q", m)
	}
	long := e
	long.Line = strings.Repeat("é", 3000)
	if out := syslogMessage(&long, "h", 1, 1000); len(out) > 1000 || !bytes.HasSuffix(out, []byte("é")) {
		t.Fatalf("syslog cut: %d", len(out))
	}
	if EndpointURL("loki", "https://logs.grafana.net/") != "https://logs.grafana.net/loki/api/v1/push" ||
		EndpointURL("loki", "http://loki:3100/loki/api/v1/push") != "http://loki:3100/loki/api/v1/push" ||
		EndpointURL("otlp", "https://otlp.example.com/otlp") != "https://otlp.example.com/otlp/v1/logs" ||
		EndpointURL("http", "https://in.example.com/x?k=1") != "https://in.example.com/x?k=1" {
		t.Fatal("endpoint URLs")
	}
}

type fakeTransport struct {
	mu   sync.Mutex
	fail error
	sent []Entry
}

func (f *fakeTransport) send(_ context.Context, batch []Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.sent = append(f.sent, batch...)
	return nil
}
func (f *fakeTransport) close() {}

func TestSenderQueue(t *testing.T) {
	ft := &fakeTransport{}
	sn := newSender(store.LogDestination{}, ft)
	for i := 0; i < maxQueueLines+10; i++ {
		sn.push(sample())
	}
	if st := sn.status(); st.Dropped != 10 || st.Queued != maxQueueLines {
		t.Fatalf("queue cap: %+v", st)
	}
	// Lines dropped for space while a batch is out aren't acked twice.
	batch, at := sn.next()
	for i := 0; i < 5; i++ {
		sn.push(sample())
	}
	sn.ack(batch, at, true, nil)
	if st := sn.status(); st.Queued != maxQueueLines-len(batch)+5 || st.Sent != uint64(len(batch)) {
		t.Fatalf("ack: %+v (batch %d)", st, len(batch))
	}
	// A permanent error drops the batch and says why.
	batch, at = sn.next()
	sn.ack(batch, at, false, errors.New("HTTP 400: bad labels"))
	if st := sn.status(); st.State != "error" || st.LastError != "HTTP 400: bad labels" {
		t.Fatalf("perm: %+v", st)
	}

	// The run loop retries a failing destination without losing lines.
	ft2 := &fakeTransport{fail: errors.New("connection refused")}
	sn2 := newSender(store.LogDestination{}, ft2)
	ctx, cancel := context.WithCancel(context.Background())
	sn2.cancel = cancel
	go sn2.run(ctx)
	sn2.push(sample())
	waitFor(t, func() bool { return sn2.status().State == "error" })
	ft2.mu.Lock()
	ft2.fail = nil
	ft2.mu.Unlock()
	waitFor(t, func() bool { ft2.mu.Lock(); defer ft2.mu.Unlock(); return len(ft2.sent) == 1 })
	cancel()
	<-sn2.done
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSyslogTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b, _ := io.ReadAll(io.LimitReader(c, 1<<20))
		got <- string(b)
	}()
	d := &store.LogDestination{Kind: "syslog", URL: ln.Addr().String(), Protocol: "tcp", Framing: "octet", Facility: 1}
	tr, err := newTransport(d, "vps")
	if err != nil {
		t.Fatal(err)
	}
	e := sample()
	if err := tr.send(context.Background(), []Entry{e, e}); err != nil {
		t.Fatal(err)
	}
	tr.close()
	msg := "<14>1 2023-11-14T22:13:20.000000Z vps shop_web abc123 app - GET / 200"
	want := strings.Repeat(fmt.Sprintf("%d %s", len(msg), msg), 2)
	if s := <-got; s != want {
		t.Fatalf("got %q\nwant %q", s, want)
	}
}

func TestHTTPTransportErrors(t *testing.T) {
	var redirects int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/logs":
			w.WriteHeader(400)
			w.Write([]byte("rejected key s3cret"))
		case "/redirect/v1/logs":
			redirects++
			http.Redirect(w, r, "https://elsewhere.example.com/", http.StatusFound)
		default:
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	d := &store.LogDestination{Kind: "otlp", URL: srv.URL, Auth: "header", Header: "X-Key", Secret: "s3cret"}
	tr, _ := newTransport(d, "")
	err := tr.send(context.Background(), []Entry{sample()})
	var perm permanentError
	if !errors.As(err, &perm) || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "400") {
		t.Fatalf("400: %v", err)
	}
	d.URL = srv.URL + "/redirect"
	tr, _ = newTransport(d, "")
	if err := tr.send(context.Background(), []Entry{sample()}); !errors.As(err, &perm) || redirects != 1 {
		t.Fatalf("redirects must not be followed: %v", err)
	}
	d.URL = srv.URL + "/down"
	d.Kind = "http"
	tr, _ = newTransport(d, "")
	if err := tr.send(context.Background(), []Entry{sample()}); err == nil || errors.As(err, &perm) {
		t.Fatalf("503 should be retried: %v", err)
	}
}

// fakeDocker serves one running container whose log stream stays open
// (follow) and one that already exited.
type fakeDocker struct {
	mu      sync.Mutex
	queries []string
	lines   chan string
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/info"):
		w.Write([]byte(`{"Name":"vps-1"}`))
	case strings.HasSuffix(r.URL.Path, "/containers/json"):
		now := time.Now().Unix()
		fmt.Fprintf(w, `[{"Id":"runrunrunrun1234","Labels":{"simplepanel.app":"1"},"State":"running","Created":%d},
			{"Id":"deaddeaddead5678","Labels":{"simplepanel.app":"1"},"State":"exited","Created":%d},
			{"Id":"otherotherother9","Labels":{"simplepanel.app":"2"},"State":"running","Created":%d}]`, now-3600, now+1, now-3600)
	case strings.Contains(r.URL.Path, "/containers/"):
		f.mu.Lock()
		f.queries = append(f.queries, r.URL.Path+"?"+r.URL.RawQuery)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		switch {
		case strings.Contains(r.URL.Path, "deaddead"):
			w.Write(frame(2, time.Now().UTC().Format(time.RFC3339Nano)+" crashed on start\n"))
		case strings.Contains(r.URL.Path, "runrun"):
			w.(http.Flusher).Flush()
			for {
				select {
				case l := <-f.lines:
					w.Write(frame(1, time.Now().UTC().Format(time.RFC3339Nano)+" "+l+"\n"))
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		default:
			w.Write(frame(1, time.Now().UTC().Format(time.RFC3339Nano)+" not wanted\n"))
		}
	default:
		w.WriteHeader(404)
	}
}

func TestShipperEndToEnd(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	p, _ := st.CreateProject(ctx, "shop")
	web := &store.App{ProjectID: p.ID, Name: "web", Source: "image", Image: "nginx", Replicas: 1}
	other := &store.App{ProjectID: p.ID, Name: "worker", Source: "image", Image: "nginx", Replicas: 1}
	st.CreateApp(ctx, web)
	st.CreateApp(ctx, other)

	var mu sync.Mutex
	var got []map[string]string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch []map[string]string
		json.NewDecoder(r.Body).Decode(&batch)
		mu.Lock()
		got = append(got, batch...)
		mu.Unlock()
	}))
	defer sink.Close()
	d := &store.LogDestination{Name: "sink", Kind: "http", Enabled: true, URL: sink.URL, Auth: "none", AppIDs: []int64{web.ID}, Builds: true, Cron: false}
	if err := st.CreateLogDestination(ctx, d); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	fd := &fakeDocker{lines: make(chan string, 10)}
	ds := &httptest.Server{Listener: ln, Config: &http.Server{Handler: fd}}
	ds.Start()
	defer ds.Close()

	sh := New(st, docker.New(sock), slog.New(slog.NewTextHandler(io.Discard, nil)))
	sctx, cancel := context.WithCancel(ctx)
	sh.Start(sctx)
	defer cancel()

	waitFor(t, func() bool { fd.mu.Lock(); defer fd.mu.Unlock(); return len(fd.queries) >= 2 })
	fd.lines <- "hello from web"
	sh.ShipText(web, "build", "", "==> Building\n==> Deployment succeeded\n")
	sh.ShipText(web, "cron", "nightly", "not wanted: cron is off")
	sh.ShipText(other, "build", "", "not wanted: other service")
	find := func(msg string) map[string]string {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range got {
			if m["message"] == msg {
				return m
			}
		}
		return nil
	}
	waitFor(t, func() bool {
		return find("hello from web") != nil && find("crashed on start") != nil && find("==> Deployment succeeded") != nil
	})
	if m := find("hello from web"); m["service"] != "web" || m["project"] != "shop" || m["host"] != "vps-1" || m["container"] != "runrunrunrun" || m["source"] != "app" {
		t.Fatalf("entry: %v", m)
	}
	if m := find("crashed on start"); m["level"] != "error" {
		t.Fatalf("stderr entry: %v", m)
	}
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	for _, m := range got {
		if strings.HasPrefix(m["message"], "not wanted") {
			t.Fatalf("shipped an unwanted line: %v", m)
		}
	}
	mu.Unlock()
	fd.mu.Lock()
	for _, q := range fd.queries {
		if strings.Contains(q, "runrun") && (!strings.Contains(q, "follow=1") || !strings.Contains(q, "since=")) {
			t.Fatalf("running container should be followed from now: %s", q)
		}
		if strings.Contains(q, "deaddead") && strings.Contains(q, "since=") {
			t.Fatalf("a container that started after the panel should be read from its first line: %s", q)
		}
	}
	fd.mu.Unlock()
	if s := sh.Statuses()[d.ID]; s.State != "ok" || s.Services != 1 {
		t.Fatalf("status: %+v", s)
	}

	// Turning the destination off stops following.
	d.Enabled = false
	st.UpdateLogDestination(ctx, d)
	sh.Reload()
	waitFor(t, func() bool { return len(sh.Statuses()) == 0 })
}

func TestSyslogTLSWithCA(t *testing.T) {
	hs := httptest.NewUnstartedServer(nil)
	hs.StartTLS()
	defer hs.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", hs.TLS)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			b, err := bufio.NewReader(c).ReadString('\n')
			c.Close()
			if err == nil {
				got <- b
			}
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	d := &store.LogDestination{Kind: "syslog", URL: "127.0.0.1:" + port, Protocol: "tls", Framing: "newline", Facility: 16}
	// Without the CA the private certificate is refused.
	tr, _ := newTransport(d, "vps")
	if err := tr.send(context.Background(), []Entry{sample()}); err == nil {
		t.Fatal("an untrusted certificate must be refused")
	}
	d.CACert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hs.Certificate().Raw}))
	tr, err = newTransport(d, "vps")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.close()
	if err := tr.send(context.Background(), []Entry{sample()}); err != nil {
		t.Fatal(err)
	}
	if s := <-got; !strings.HasPrefix(s, "<134>1 ") || !strings.HasSuffix(s, "GET / 200\n") {
		t.Fatalf("got %q", s)
	}
}
