package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func port(t *testing.T, addr string) string {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := port(t, ln.Addr().String())
	if err := run([]string{"tcp", p}); err != nil {
		t.Fatalf("listening port: %v", err)
	}
	ln.Close()
	if run([]string{"tcp", p}) == nil {
		t.Fatal("closed port passed")
	}
}

func TestHTTP(t *testing.T) {
	code := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()
	p := port(t, srv.Listener.Addr().String())
	if err := run([]string{"http", p, "/health"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []int{503, 500} {
		code = c
		if run([]string{"http", p, "/health"}) == nil {
			t.Errorf("status %d passed", c)
		}
	}
	code = 200
	if run([]string{"http", p, "/other"}) == nil {
		t.Error("404 passed")
	}
	if run([]string{"http", p, "/a b"}) == nil || run([]string{"tcp", strconv.Itoa(70000)}) == nil {
		t.Error("bad input passed")
	}
}
