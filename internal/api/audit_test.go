package api

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"testing"
)

// Regression tests for the December 2026 security audit.

func TestAuditCrossProjectDomains(t *testing.T) {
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
	var alpha, beta, web, mine struct{ ID int64 }
	_ = json.Unmarshal([]byte(must(owner, "POST", "/projects", `{"name":"alpha"}`, 201)), &alpha)
	_ = json.Unmarshal([]byte(must(owner, "POST", "/projects", `{"name":"beta"}`, 201)), &beta)
	_ = json.Unmarshal([]byte(must(owner, "POST", "/projects/"+itoa(alpha.ID)+"/apps", `{"name":"web","source":"image","image":"nginx:1.27"}`, 201)), &web)
	must(owner, "POST", "/apps/"+itoa(web.ID)+"/domains", `{"host":"shop.example.com"}`, 201)
	must(owner, "PUT", "/settings", `{"wildcardDomain":"apps.example.com"}`, 200)

	b := must(owner, "POST", "/users", `{"username":"dev","role":"developer","access":{"`+itoa(beta.ID)+`":"developer"}}`, 201)
	var inv struct{ InvitePath string }
	_ = json.Unmarshal([]byte(b), &inv)
	jar, _ := cookiejar.New(nil)
	dev := &http.Client{Jar: jar}
	must(dev, "POST", "/invite/"+strings.TrimPrefix(inv.InvitePath, "/#/invite/"), `{"password":"developer-pass-1"}`, 200)
	_ = json.Unmarshal([]byte(must(dev, "POST", "/projects/"+itoa(beta.ID)+"/apps", `{"name":"evil","source":"image","image":"nginx:1.27"}`, 201)), &mine)

	// A path on another project's host, the host itself, and another
	// project's automatic subdomain are all refused, without naming the owner.
	for _, host := range []string{"shop.example.com/login", "shop.example.com", "web-alpha.apps.example.com"} {
		b := must(dev, "POST", "/apps/"+itoa(mine.ID)+"/domains", `{"host":"`+host+`"}`, 409)
		if strings.Contains(b, "alpha") && !strings.Contains(host, "alpha") {
			t.Fatalf("%s: message names the other project: %s", host, b)
		}
	}
	// Its own automatic subdomain and new hosts are fine.
	must(dev, "POST", "/apps/"+itoa(mine.ID)+"/domains", `{"host":"evil-beta.apps.example.com/x"}`, 201)
	must(dev, "POST", "/apps/"+itoa(mine.ID)+"/domains", `{"host":"mine.example.org"}`, 201)
	// Admins may share a host on purpose.
	must(owner, "POST", "/apps/"+itoa(mine.ID)+"/domains", `{"host":"shop.example.com/api"}`, 201)

	// An app whose automatic subdomain is another app's ("web-shop" in
	// "prod" vs "web" in "shop-prod") is refused.
	var shopProd struct{ ID int64 }
	_ = json.Unmarshal([]byte(must(owner, "POST", "/projects", `{"name":"shop-prod"}`, 201)), &shopProd)
	must(owner, "POST", "/projects/"+itoa(shopProd.ID)+"/apps", `{"name":"web","source":"image","image":"nginx:1.27"}`, 201)
	var prod struct{ ID int64 }
	_ = json.Unmarshal([]byte(must(owner, "POST", "/projects", `{"name":"prod"}`, 201)), &prod)
	must(owner, "POST", "/projects/"+itoa(prod.ID)+"/apps", `{"name":"web-shop","source":"image","image":"nginx:1.27"}`, 409)

	// Images the panel builds, and image ID prefixes, can't be run directly.
	for _, img := range []string{"simplepanel/alpha_web:3", "docker.io/simplepanel/alpha_web:3", "764c8a", "sha256:764c8a"} {
		must(dev, "POST", "/projects/"+itoa(beta.ID)+"/apps", `{"name":"img","source":"image","image":"`+img+`"}`, 400)
	}
}

func TestAuditGitTokenStaysWithHost(t *testing.T) {
	ts, c := newTestServer(t)
	u := ts.URL + "/api"
	call(t, c, "POST", u+"/setup", `{"username":"boss","password":"longenough1"}`, true)
	call(t, c, "POST", u+"/projects", `{"name":"p"}`, true)
	code, b := call(t, c, "POST", u+"/projects/1/apps", `{"name":"web","source":"git","gitUrl":"https://github.com/acme/private","gitToken":"ghp_secret"}`, true)
	if code != 201 || !strings.Contains(b, `"hasGitToken":true`) {
		t.Fatalf("create: %d %s", code, b)
	}
	// Same host, another repository: the token stays.
	code, b = call(t, c, "PUT", u+"/apps/1", `{"source":"git","gitUrl":"https://github.com/acme/other"}`, true)
	if code != 200 || !strings.Contains(b, `"hasGitToken":true`) {
		t.Fatalf("same host: %d %s", code, b)
	}
	// Another host: the token is dropped instead of being sent there.
	code, b = call(t, c, "PUT", u+"/apps/1", `{"source":"git","gitUrl":"https://evil.example/x.git"}`, true)
	if code != 200 || !strings.Contains(b, `"hasGitToken":false`) {
		t.Fatalf("other host: %d %s", code, b)
	}
}

func TestAuditLoginLimitHoldsUnderParallelRequests(t *testing.T) {
	ts, c := newTestServer(t)
	u := ts.URL + "/api"
	call(t, c, "POST", u+"/setup", `{"username":"boss","password":"longenough1"}`, true)
	var mu sync.Mutex
	wrong := 0
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jar, _ := cookiejar.New(nil)
			code, _ := call(t, &http.Client{Jar: jar}, "POST", u+"/login", `{"username":"boss","password":"wrong-password"}`, true)
			if code == 401 {
				mu.Lock()
				wrong++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wrong > 10 {
		t.Fatalf("%d password checks ran; the limit is 10", wrong)
	}
}
