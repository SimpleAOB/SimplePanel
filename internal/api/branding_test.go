package api

import (
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
)

func TestBranding(t *testing.T) {
	ts, owner := newTestServer(t)
	u := ts.URL + "/api"
	must := func(c *http.Client, method, path, body string, want int) string {
		t.Helper()
		code, b := call(t, c, method, u+path, body, true)
		if code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, code, want, b)
		}
		return b
	}
	must(owner, "POST", "/setup", `{"username":"boss","password":"longenough1"}`, 201)

	// Defaults: nothing set.
	if b := must(owner, "GET", "/branding", "", 200); !strings.Contains(b, `"name":""`) || !strings.Contains(b, `"color":""`) {
		t.Fatalf("default branding: %s", b)
	}

	// Bad input is refused.
	must(owner, "PUT", "/branding", `{"color":"pink"}`, 400)
	must(owner, "PUT", "/branding", `{"color":"red; background:url(x)"}`, 400)
	must(owner, "PUT", "/branding", `{"color":"#12345"}`, 400)
	must(owner, "PUT", "/branding", `{"name":"`+strings.Repeat("x", 41)+`"}`, 400)
	must(owner, "PUT", "/branding", `{"text":"`+strings.Repeat("x", 101)+`"}`, 400)

	// Control and bidi characters are dropped, whitespace collapsed.
	b := must(owner, "PUT", "/branding", `{"name":"  Prod‮ EU\n","color":"#C0392B","text":"THIS IS PROD,\t DANGER"}`, 200)
	if !strings.Contains(b, `"name":"Prod EU"`) || !strings.Contains(b, `"color":"#c0392b"`) || !strings.Contains(b, `"text":"THIS IS PROD, DANGER"`) {
		t.Fatalf("saved branding: %s", b)
	}
	// Partial update keeps the rest.
	b = must(owner, "PUT", "/branding", `{"color":"red"}`, 200)
	if !strings.Contains(b, `"name":"Prod EU"`) || !strings.Contains(b, `"color":"red"`) {
		t.Fatalf("partial update: %s", b)
	}

	// Signed-out visitors don't see it unless the admin opts in.
	jar, _ := cookiejar.New(nil)
	anon := &http.Client{Jar: jar}
	if b := must(anon, "GET", "/setup", "", 200); strings.Contains(b, "Prod EU") {
		t.Fatalf("sign-in page leaked the name: %s", b)
	}
	must(anon, "GET", "/branding", "", 401)
	must(anon, "PUT", "/branding", `{"name":"x"}`, 401)
	must(owner, "PUT", "/branding", `{"signIn":true}`, 200)
	if b := must(anon, "GET", "/setup", "", 200); !strings.Contains(b, `"name":"Prod EU"`) {
		t.Fatalf("sign-in page should show the name: %s", b)
	}

	// Other roles see it but can't change it.
	inv := must(owner, "POST", "/users", `{"username":"viewer","role":"viewer","allProjects":true}`, 201)
	tok := inv[strings.Index(inv, "/#/invite/")+len("/#/invite/"):]
	tok = tok[:strings.IndexByte(tok, '"')]
	jar2, _ := cookiejar.New(nil)
	viewer := &http.Client{Jar: jar2}
	must(viewer, "POST", "/invite/"+tok, `{"password":"viewer-pass-12"}`, 200)
	if b := must(viewer, "GET", "/branding", "", 200); !strings.Contains(b, "Prod EU") {
		t.Fatalf("viewer branding: %s", b)
	}
	must(viewer, "PUT", "/branding", `{"name":"pwned"}`, 403)
}
