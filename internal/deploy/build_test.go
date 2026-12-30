package deploy

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/store"
)

func guard(t *testing.T, df string, bases map[string]baseImage) (string, []string, error) {
	t.Helper()
	var got []string
	out, changed, err := guardDockerfile(df, dockerfileGuard{
		Platform: "linux/amd64",
		Base: func(ref string) (baseImage, error) {
			b, ok := bases[ref]
			if !ok && ref != "alpine" {
				return b, errors.New("unexpected base " + ref)
			}
			return b, nil
		},
		Fetch: func(url, name string) error { got = append(got, url+" > "+name); return nil },
	})
	if err == nil && !changed && out != df {
		t.Error("text changed but not reported")
	}
	return out, got, err
}

func TestGuardDockerfileRewritesRemoteAdd(t *testing.T) {
	const u = "http://10.0.0.5/x.txt"
	fetch := []string{u + " > .simplepanel-add/0/x.txt"}
	copied := "COPY .simplepanel-add/0/x.txt /d/"
	for _, c := range []struct{ name, df, want string }{
		{"plain", "FROM alpine\nADD " + u + " /d/", copied},
		{"lower case", "from alpine\nadd " + u + " /d/", copied},
		{"tab", "FROM alpine\nADD\t" + u + "\t/d/", copied},
		{"flags", "FROM alpine\nADD --chown=1:1 " + u + " /d/", "COPY --chown=1:1 .simplepanel-add/0/x.txt /d/"},
		{"json", "FROM alpine\nADD [\"" + u + "\", \"/a b\"]", `COPY [".simplepanel-add/0/x.txt","/a b"]`},
		{"quotes", "FROM alpine\nADD \"ht\"'tp'://10.0.0.5/x.txt /d/", copied},
		{"escape", "FROM alpine\nADD ht\\tp://10.0.0.5/x.txt /d/", copied},
		{"continued", "FROM alpine\nADD \\\n# note\n\n  http://10.0.\\\n0.5/x.txt /d/", copied},
		{"backtick", "# escape=`\nFROM alpine\nADD `\n " + u + " /d/", copied},
		{"arg", "FROM alpine\nARG V=x\nADD http://10.0.0.5/${V}.txt /d/", copied},
		{"global arg", "ARG H=10.0.0.5\nFROM alpine\nARG H\nADD http://$H/x.txt /d/", copied},
		{"env", "FROM alpine\nENV A=http B=\"://10.0.0.5\"\nADD $A$B/x.txt /d/", copied},
		{"legacy env", "FROM alpine\nENV A " + u + "\nADD $A /d/", copied},
		{"env beats arg", "FROM alpine\nENV A=" + u + "\nARG A=local\nADD $A /d/", copied},
		{"default", "FROM alpine\nADD ${NOPE:-" + u + "} /d/", copied},
		{"base env", "FROM evil\nARG A=local\nADD $A /d/", copied},
		{"parent stage", "FROM alpine AS a\nENV A=" + u + "\nFROM a\nADD $A /d/", copied},
		{"trigger env", "FROM trig\nADD $T /d/", copied},
		{"mixed", "FROM alpine\nADD local.txt " + u + " /d/", "ADD local.txt /d/\n" + copied},
	} {
		out, got, err := guard(t, c.df, map[string]baseImage{
			"evil": {Env: []string{"A=" + u}}, "trig": {OnBuild: []string{"ENV T=" + u}},
		})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !slices.Equal(got, fetch) || !strings.Contains(out, c.want) || strings.Contains(out, "ADD http") {
			t.Errorf("%s: fetched %v\n%s", c.name, got, out)
		}
	}
}

func TestGuardDockerfileRefuses(t *testing.T) {
	bases := map[string]baseImage{
		"trig":  {OnBuild: []string{"ADD http://10.0.0.5/x /x"}},
		"trig2": {OnBuild: []string{"# c\nADD\thttp://10.0.0.5/x /x"}},
		"trig3": {OnBuild: []string{`ADD ["$X", "/x"]`}},
	}
	for name, df := range map[string]string{
		"base trigger":           "FROM trig",
		"base trigger, comment":  "FROM trig2",
		"base trigger, variable": "FROM trig3",
		"own trigger":            "FROM alpine\nONBUILD ADD http://10.0.0.5/x /x",
		"own trigger, tab":       "FROM alpine\nONBUILD\tADD\thttp://10.0.0.5/x /x",
		"odd variable":           "FROM alpine\nENV A=xhttp://10.0.0.5/x\nADD ${A#x} /x",
		"odd variable in env":    "FROM alpine\nENV A=xhttp://10.0.0.5/x\nENV B=${A#x}\nADD $B /x",
		"odd env hidden by arg":  "FROM alpine\nENV A=xhttp://10.0.0.5/x\nENV B=${A#x}\nARG B=local\nADD $B /x",
		"nested default":         "FROM alpine\nADD ${A:-${B:-http://10.0.0.5/x}} /x",
		"heredoc hides env":      "FROM alpine\nENV A=http://10.0.0.5/x\nRUN <<EOF\nENV A=local\nEOF\nADD $A /x",
		"no file name":           "FROM alpine\nADD http://10.0.0.5/ /x",
		"other processor":        "FROM --platform=linux/arm64 alpine",
		"unknown base":           "ARG B=nope\nFROM $B",
	} {
		if out, got, err := guard(t, df, bases); err == nil {
			t.Errorf("%s: accepted, fetched %v\n%s", name, got, out)
		}
	}
}

func TestGuardDockerfileLeavesOthersAlone(t *testing.T) {
	for _, df := range []string{
		"# syntax=docker/dockerfile:1\nARG V=\nFROM --platform=linux/amd64 alpine${V} AS a\nWORKDIR /src\nCOPY . .\nRUN curl http://x/ && \\\n  echo hi\nFROM a\nADD app.tar.gz /\nADD $DIR/x /y\nFROM scratch\nCOPY --from=a /x /x\n",
		"FROM alpine\r\nRUN <<EOF\r\necho\r\nEOF\r\nADD a.tar /\r\n",
		"FROM alpine\nONBUILD ADD . /app\nONBUILD ADD [\"a\", \"/b\"]\n",
	} {
		out, got, err := guard(t, df, nil)
		if err != nil || out != df || len(got) > 0 {
			t.Errorf("%q: %v %v\n%s", df, err, got, out)
		}
	}
}

func TestLookupServers(t *testing.T) {
	for conf, want := range map[string]string{
		"nameserver 127.0.0.11\n# ExtServers: [host(127.0.0.53) host(10.0.0.2)]\n": "",
		"nameserver 127.0.0.11\n# ExtServers: [10.0.0.2 2001:db8::1 8.8.8.8]\n":    "10.0.0.2,8.8.8.8",
		"nameserver 127.0.0.11\n":                    "",
		"nameserver 10.0.0.2\nnameserver x;reboot\n": "10.0.0.2",
	} {
		if got := strings.Join(lookupServers(conf), ","); got != want {
			t.Errorf("%q: %q, want %q", conf, got, want)
		}
	}
}

func TestBuildSlots(t *testing.T) {
	var s buildSlots
	limit := 2
	take := func(ctx context.Context) (int, error) { return s.take(ctx, func() int { return limit }, nil) }
	a, _ := take(t.Context())
	b, _ := take(t.Context())
	if a != 0 || b != 1 {
		t.Fatalf("slots %d %d", a, b)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := take(ctx); err == nil {
		t.Fatal("third build started")
	}
	got := make(chan int)
	go func() { i, _ := take(t.Context()); got <- i }()
	s.release(a)
	if i := <-got; i != 0 {
		t.Fatalf("reused slot %d", i)
	}
}

func TestBuildSettings(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if l := LoadBuildSettings(t.Context(), st).Effective(700); l != (BuildLimits{MemoryMB: 700, Minutes: 30, Concurrent: 2}) {
		t.Errorf("defaults %+v", l)
	}
	for _, b := range []BuildSettings{{CPUs: 0.01}, {CPUs: -1}, {CPUs: 1e6}, {MemoryMB: 10}, {MemoryMB: 4096}, {Minutes: 999}, {Concurrent: 99}, {Minutes: -1}} {
		if SaveBuildSettings(t.Context(), st, b, 2048) == nil {
			t.Errorf("%+v accepted", b)
		}
	}
	want := BuildSettings{CPUs: 0.5, MemoryMB: 1024, Minutes: 10, Concurrent: 1}
	if err := SaveBuildSettings(t.Context(), st, want, 2048); err != nil {
		t.Fatal(err)
	}
	if got := LoadBuildSettings(t.Context(), st); got != want {
		t.Errorf("got %+v", got)
	}
}
