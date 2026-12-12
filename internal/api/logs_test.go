package api

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/deploy"
	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// fakeLogs is a Docker socket that serves one service's logs, honouring
// tail and since like Docker does.
type fakeLogs struct {
	lines []string // each with its RFC 3339 timestamp
	tails []string
}

func (f *fakeLogs) handler(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if i := strings.Index(p[1:], "/"); strings.HasPrefix(p, "/v") && i > 0 {
		p = p[i+1:]
	}
	switch {
	case p == "/_ping":
		w.Write([]byte("OK"))
	case p == "/version":
		w.Write([]byte(`{"ApiVersion":"1.45"}`))
	case p == "/tasks":
		// One running container and one that stopped (whose output isn't live).
		w.Write([]byte(`[{"ID":"t-old","DesiredState":"shutdown","CreatedAt":"2026-12-01T09:00:00Z","Status":{"State":"shutdown"}},` +
			`{"ID":"t-web","DesiredState":"running","CreatedAt":"2026-12-01T10:00:00Z","Status":{"State":"running"}}]`))
	case p == "/tasks/t-old/logs":
		w.Write([]byte("must not be read"))
	case strings.HasSuffix(p, "/logs"):
		q := r.URL.Query()
		f.tails = append(f.tails, q.Get("tail"))
		since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
		var out []string
		for _, l := range f.lines {
			ts, _ := time.Parse(time.RFC3339Nano, strings.SplitN(l, " ", 2)[0])
			if since == 0 || ts.Unix() >= since {
				out = append(out, l)
			}
		}
		if n, err := strconv.Atoi(q.Get("tail")); err == nil && n < len(out) {
			out = out[len(out)-n:]
		}
		for _, l := range out {
			b := []byte(l + "\n")
			hdr := make([]byte, 8)
			hdr[0] = 1
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(b)))
			w.Write(hdr)
			w.Write(b)
		}
	default:
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"not found"}`))
	}
}

func TestLogPagingAndSearch(t *testing.T) {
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
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	fl := &fakeLogs{}
	for i := 0; i < 1000; i++ {
		msg := fmt.Sprintf("GET /item/%d 200", i)
		if i%100 == 7 {
			msg = fmt.Sprintf("ERROR item %d failed", i)
		}
		fl.lines = append(fl.lines, base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano)+" "+msg)
	}
	fd := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(fl.handler)}}
	fd.Start()
	t.Cleanup(fd.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dc := docker.New(sock)
	dm := deploy.NewManager(deploy.Config{Network: "simplepanel", ProxyDir: t.TempDir(), WorkDir: t.TempDir()}, st, dc, log)
	ts := httptest.NewServer(New(st, dc, dm, fstest.MapFS{"index.html": {Data: []byte("ui")}}, log, "test").Handler())
	t.Cleanup(ts.Close)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	u := ts.URL + "/api"
	if code, b := call(t, c, "POST", u+"/setup", `{"username":"admin","password":"longenough1"}`, true); code != 201 {
		t.Fatalf("setup: %d %s", code, b)
	}
	if code, b := call(t, c, "POST", u+"/projects", `{"name":"shop"}`, true); code != 201 {
		t.Fatalf("project: %d %s", code, b)
	}
	ctx := t.Context()
	ps, _ := st.Projects(ctx)
	app := deploy.NewDatabaseApp(deploy.EngineByKey("postgres"), ps[0].ID, "shop", "db", deploy.DBCredentials{}, store.RandomToken)
	if err := st.CreateApp(ctx, app); err != nil {
		t.Fatal(err)
	}

	type page struct {
		Logs    string
		Count   int
		Older   string
		Newest  string
		Partial bool
	}
	get := func(query string) page {
		t.Helper()
		code, b := call(t, c, "GET", u+"/apps/"+itoa(app.ID)+"/logs?"+query, "", false)
		if code != 200 {
			t.Fatalf("logs %s: %d %s", query, code, b)
		}
		var p page
		json.Unmarshal([]byte(b), &p)
		return p
	}

	// The first page is the end of the log, read with a small tail.
	fl.tails = nil
	p := get("tail=300")
	if p.Count != 300 || !strings.HasSuffix(p.Logs, "GET /item/999 200\n") || p.Older == "" || p.Newest == "" {
		t.Fatalf("first page: count=%d older=%q", p.Count, p.Older)
	}
	if fl.tails[0] != "301" {
		t.Fatalf("read %s lines for a 300-line page", fl.tails[0])
	}
	// Paging back reaches the start without repeats.
	seen := strings.Count(p.Logs, "\n")
	for p.Older != "" {
		p = get("tail=300&before=" + url.QueryEscape(p.Older))
		seen += p.Count
	}
	if seen != 1000 || !strings.HasPrefix(p.Logs, base.Format(time.RFC3339Nano)+" GET /item/0 ") {
		t.Fatalf("paged %d lines, last page starts %q", seen, p.Logs[:40])
	}

	// Search runs on the server over the whole log.
	p = get("tail=5&q=" + url.QueryEscape("item 9"))
	if p.Count != 1 || !strings.Contains(p.Logs, "ERROR item 907") {
		t.Fatalf("search: %q", p.Logs)
	}
	p = get("tail=300&level=error")
	if p.Count != 10 || p.Older != "" {
		t.Fatalf("level: count=%d older=%q", p.Count, p.Older)
	}
	p = get("tail=4&q=" + url.QueryEscape(`item/99\d `) + "&regex=1")
	if p.Count != 4 || p.Older == "" {
		t.Fatalf("regex page: %d %q", p.Count, p.Older)
	}
	p2 := get("tail=4&q=" + url.QueryEscape(`item/99\d `) + "&regex=1&before=" + url.QueryEscape(p.Older))
	if p2.Count != 4 || !strings.Contains(p2.Logs, "/item/992 ") {
		t.Fatalf("regex page 2: %q", p2.Logs)
	}
	if code, _ := call(t, c, "GET", u+"/apps/"+itoa(app.ID)+"/logs?q=(&regex=1", "", false); code != 400 {
		t.Fatalf("bad regex: %d", code)
	}
	if code, _ := call(t, c, "GET", u+"/apps/"+itoa(app.ID)+"/logs?before=nope", "", false); code != 400 {
		t.Fatalf("bad cursor: %d", code)
	}

	// Polling with the newest cursor returns only new lines.
	p = get("tail=100")
	fl.lines = append(fl.lines, base.Add(1000*time.Second).Format(time.RFC3339Nano)+" GET /new 200")
	n := get("after=" + url.QueryEscape(p.Newest))
	if n.Count != 1 || !strings.Contains(n.Logs, "/new") {
		t.Fatalf("poll: %q", n.Logs)
	}
	if n2 := get("after=" + url.QueryEscape(n.Newest)); n2.Count != 0 || n2.Newest != n.Newest {
		t.Fatalf("second poll: %+v", n2)
	}

	// A stopped launch pages from the database.
	run := &store.AppRun{AppID: app.ID, TaskID: "t1", State: "failed", StartedAt: base.Unix()}
	if err := st.CreateAppRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := st.ArchiveAppRun(ctx, run.ID, strings.Join(fl.lines[:50], "\n")+"\n", true); err != nil {
		t.Fatal(err)
	}
	p = get("tail=20&run=1")
	if p.Count != 20 || !strings.Contains(p.Logs, "/item/49 ") || p.Older == "" {
		t.Fatalf("launch page: %d %q", p.Count, p.Older)
	}

	// The MCP tool shows a page with a footer that says how to go on.
	code, b := call(t, c, "POST", u+"/tokens", `{"name":"ai","scope":"read"}`, true)
	if code != 201 {
		t.Fatalf("token: %d %s", code, b)
	}
	var tok struct{ Secret string }
	json.Unmarshal([]byte(b), &tok)
	tool := func(args string) string {
		t.Helper()
		_, out := mcpPost(t, ts.URL, tok.Secret, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_logs","arguments":`+args+`}}`, nil)
		res, _ := out["result"].(map[string]any)
		content, _ := res["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("get_logs %s: %v", args, out)
		}
		return content[0].(map[string]any)["text"].(string)
	}
	txt := tool(`{"service":"shop/db"}`)
	if !strings.HasPrefix(txt, base.Add(901*time.Second).Format(time.RFC3339Nano)+" GET /item/901 ") || !strings.Contains(txt, "--- 100 lines.") || !strings.Contains(txt, `cursor="T`) {
		t.Fatalf("get_logs default page:\n%s", txt[len(txt)-300:])
	}
	cur := txt[strings.Index(txt, `cursor="`)+8:]
	cur = cur[:strings.Index(cur, `"`)]
	txt = tool(`{"service":"shop/db","limit":3,"cursor":"` + cur + `"}`)
	if !strings.Contains(txt, "GET /item/898 200") || strings.Contains(txt, "/item/901 ") {
		t.Fatalf("get_logs page 2:\n%s", txt)
	}
	txt = tool(`{"service":"shop/db","level":"error","limit":3}`)
	if !strings.Contains(txt, "ERROR item 707") || !strings.Contains(txt, "--- 3 matching lines.") {
		t.Fatalf("get_logs errors:\n%s", txt)
	}
	txt = tool(`{"service":"shop/db","search":"no such text"}`)
	if !strings.HasPrefix(txt, "No lines match.") {
		t.Fatalf("get_logs no match:\n%s", txt)
	}
	txt = tool(`{"service":"shop/db","launch":1,"limit":100}`)
	if !strings.Contains(txt, "Only the last 1024 KB") || !strings.Contains(txt, "This is the start of the log.") {
		t.Fatalf("get_logs launch:\n%s", txt)
	}
}
