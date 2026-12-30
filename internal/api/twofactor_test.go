package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/twofactor"
)

func newClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

// enroll turns on two-factor sign-in with the current step's code.
func enroll(t *testing.T, c *http.Client, u, password string) (secret string, backup []string) {
	t.Helper()
	code, b := call(t, c, "POST", u+"/me/2fa/setup", `{"password":"`+password+`"}`, true)
	var set struct {
		Secret, URI string
		QR          twofactor.QR
	}
	if _ = json.Unmarshal([]byte(b), &set); code != 200 || set.Secret == "" || set.QR.Size == 0 {
		t.Fatalf("setup: %d %s", code, b)
	}
	if code, _ := call(t, c, "POST", u+"/me/2fa/enable", `{"code":"abc"}`, true); code != 400 {
		t.Fatalf("enable with a wrong code: %d", code)
	}
	// The previous step's code, so the tests can still use the current one.
	otp, _ := twofactor.Code(set.Secret, twofactor.Step(time.Now())-1)
	code, b = call(t, c, "POST", u+"/me/2fa/enable", `{"code":"`+otp+`"}`, true)
	var en struct{ BackupCodes []string }
	if _ = json.Unmarshal([]byte(b), &en); code != 200 || len(en.BackupCodes) != twofactor.BackupCodes {
		t.Fatalf("enable: %d %s", code, b)
	}
	return set.Secret, en.BackupCodes
}

func login(t *testing.T, c *http.Client, u, user, pw, otp string) (int, string) {
	t.Helper()
	return call(t, c, "POST", u+"/login", fmt.Sprintf(`{"username":%q,"password":%q,"otp":%q}`, user, pw, otp), true)
}

func TestTwoFactorSignIn(t *testing.T) {
	ts, owner := newTestServer(t)
	u := ts.URL + "/api"
	const pw = "longenough1"
	call(t, owner, "POST", u+"/setup", `{"username":"boss","password":"`+pw+`"}`, true)
	other := newClient()
	if code, _ := login(t, other, u, "boss", pw, ""); code != 200 {
		t.Fatal("sign-in without two-factor")
	}
	if code, _ := call(t, owner, "POST", u+"/me/2fa/setup", `{"password":"not my password"}`, true); code != 400 {
		t.Fatalf("setup needs the password: %d", code)
	}
	secret, backup := enroll(t, owner, u, pw)
	if code, _ := call(t, other, "GET", u+"/me", "", false); code != 401 {
		t.Fatalf("turning it on should sign out other sessions: %d", code)
	}

	c := newClient()
	code, b := login(t, c, u, "boss", pw, "")
	if code != 401 || !strings.Contains(b, `"two_factor"`) {
		t.Fatalf("password alone: %d %s", code, b)
	}
	if code, _ := call(t, c, "GET", u+"/me", "", false); code != 401 {
		t.Fatalf("the password alone must not create a session: %d", code)
	}
	// A wrong password never reveals that two-factor is on.
	if _, b := login(t, c, u, "boss", "wrong-password", ""); strings.Contains(b, "two_factor") {
		t.Fatalf("wrong password: %s", b)
	}
	otp, _ := twofactor.Code(secret, twofactor.Step(time.Now()))
	if code, b := login(t, c, u, "boss", pw, otp[:3]+" "+otp[3:]); code != 200 {
		t.Fatalf("with the code: %d %s", code, b)
	}
	if code, _ := login(t, newClient(), u, "boss", pw, otp); code != 401 {
		t.Fatalf("a code works only once: %d", code)
	}
	if code, _ := login(t, newClient(), u, "boss", pw, strings.ToUpper(backup[0])); code != 200 {
		t.Fatalf("backup code: %d", code)
	}
	if code, _ := login(t, newClient(), u, "boss", pw, backup[0]); code != 401 {
		t.Fatalf("a backup code works only once: %d", code)
	}
	if _, b := call(t, c, "GET", u+"/me/2fa", "", false); !strings.Contains(b, `"backupCodesLeft":9`) {
		t.Fatalf("status: %s", b)
	}

	// Setup can't replace an active secret; turning it off needs both.
	if code, _ := call(t, c, "POST", u+"/me/2fa/setup", `{"password":"`+pw+`"}`, true); code != 409 {
		t.Fatalf("setup while on: %d", code)
	}
	if code, _ := call(t, c, "POST", u+"/me/2fa/disable", `{"password":"`+pw+`"}`, true); code != 400 {
		t.Fatalf("turn off without a code: %d", code)
	}
	code, b = call(t, c, "POST", u+"/me/2fa/codes", `{"password":"`+pw+`","code":"`+backup[1]+`"}`, true)
	var nc struct{ BackupCodes []string }
	if _ = json.Unmarshal([]byte(b), &nc); code != 200 || len(nc.BackupCodes) != 10 {
		t.Fatalf("new codes: %d %s", code, b)
	}
	if code, _ := login(t, newClient(), u, "boss", pw, backup[2]); code != 401 {
		t.Fatalf("old backup codes must stop working: %d", code)
	}
	if code, b := call(t, c, "POST", u+"/me/2fa/disable", `{"password":"`+pw+`","code":"`+nc.BackupCodes[0]+`"}`, true); code != 200 {
		t.Fatalf("turn off: %d %s", code, b)
	}
	if code, _ := login(t, newClient(), u, "boss", pw, ""); code != 200 {
		t.Fatalf("sign-in after turning it off: %d", code)
	}
}

func TestTwoFactorCodeGuessingIsLimitedPerUser(t *testing.T) {
	ts, owner := newTestServer(t)
	u := ts.URL + "/api"
	call(t, owner, "POST", u+"/setup", `{"username":"boss","password":"longenough1"}`, true)
	secret, _ := enroll(t, owner, u, "longenough1")
	last := 0
	for i := 0; i < 6; i++ {
		last, _ = login(t, newClient(), u, "boss", "longenough1", "zzzzz-zzzzz")
	}
	if last != 429 {
		t.Fatalf("sixth wrong code: %d", last)
	}
	otp, _ := twofactor.Code(secret, twofactor.Step(time.Now()))
	if code, _ := login(t, newClient(), u, "boss", "longenough1", otp); code != 429 {
		t.Fatalf("a right code during the lock: %d", code)
	}
}

func TestResetLinkDoesNotSkipTwoFactor(t *testing.T) {
	ts, owner := newTestServer(t)
	u := ts.URL + "/api"
	call(t, owner, "POST", u+"/setup", `{"username":"boss","password":"longenough1"}`, true)
	link := func(b string) string {
		var v struct{ InvitePath string }
		_ = json.Unmarshal([]byte(b), &v)
		return strings.TrimPrefix(v.InvitePath, "/#/invite/")
	}
	_, b := call(t, owner, "POST", u+"/users", `{"username":"dev","role":"developer","allProjects":true}`, true)
	dev := newClient()
	call(t, dev, "POST", u+"/invite/"+link(b), `{"password":"developer-1"}`, true)
	enroll(t, dev, u, "developer-1")

	_, b = call(t, owner, "POST", u+"/users/2/reset", "", true)
	d2 := newClient()
	code, b := call(t, d2, "POST", u+"/invite/"+link(b), `{"password":"developer-2"}`, true)
	if code != 200 || !strings.Contains(b, `"signInNeeded":true`) {
		t.Fatalf("reset: %d %s", code, b)
	}
	if code, _ := call(t, d2, "GET", u+"/me", "", false); code != 401 {
		t.Fatalf("a reset link must not sign in past two-factor: %d", code)
	}
	// Developers can't turn off anyone's; an admin can, but not the owner's.
	if code, _ := call(t, owner, "DELETE", u+"/users/1/2fa", "", true); code != 403 {
		t.Fatalf("owner's two-factor through the API: %d", code)
	}
	if code, _ := call(t, owner, "DELETE", u+"/users/2/2fa", "", true); code != 200 {
		t.Fatal("admin turns it off")
	}
	if code, _ := login(t, d2, u, "dev", "developer-2", ""); code != 200 {
		t.Fatalf("sign-in after an admin turned it off: %d", code)
	}
}

func TestTokensCannotTouchTwoFactor(t *testing.T) {
	ts, owner := newTestServer(t)
	u := ts.URL + "/api"
	call(t, owner, "POST", u+"/setup", `{"username":"boss","password":"longenough1"}`, true)
	_, b := call(t, owner, "POST", u+"/tokens", `{"name":"ci","scope":"full","api":true}`, true)
	var tok struct{ Secret string }
	if _ = json.Unmarshal([]byte(b), &tok); tok.Secret == "" {
		t.Fatal(b)
	}
	for _, rq := range [][2]string{{"GET", "/me/2fa"}, {"POST", "/me/2fa/setup"}, {"POST", "/me/2fa/enable"},
		{"POST", "/me/2fa/disable"}, {"POST", "/me/2fa/codes"}, {"DELETE", "/users/1/2fa"}} {
		r, _ := http.NewRequest(rq[0], u+rq[1], strings.NewReader(`{"password":"longenough1"}`))
		r.Header.Set("Authorization", "Bearer "+tok.Secret)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 403 {
			t.Errorf("%s %s with a token: %d", rq[0], rq[1], res.StatusCode)
		}
	}
}

func TestOwnerRecovery(t *testing.T) {
	ts, owner := newTestServer(t)
	srv := lastServer
	u := ts.URL + "/api"
	call(t, owner, "POST", u+"/setup", `{"username":"boss","password":"longenough1"}`, true)
	enroll(t, owner, u, "longenough1")
	_, b := call(t, owner, "POST", u+"/tokens", `{"name":"ci","scope":"full","api":true}`, true)
	if !strings.Contains(b, "sp_") {
		t.Fatal(b)
	}

	// Not on the panel's port, under any name.
	for _, p := range []string{"/begin", "/check", "/recover/both", "/api/begin", "/api/recover/both"} {
		if code, b := call(t, owner, "POST", ts.URL+p, "", true); code < 400 || strings.HasPrefix(b, "ok") {
			t.Errorf("POST %s: %d %s", p, code, b)
		}
	}

	proc := t.TempDir()
	rs := httptest.NewServer(srv.recoveryHandler(proc))
	defer rs.Close()
	post := func(path, name, body string) string {
		t.Helper()
		r, _ := http.NewRequest("POST", rs.URL+path, strings.NewReader(body))
		r.Header.Set("X-Recover-Pid", "300")
		r.Header.Set("X-Recover-Name", name)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := res.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				return strings.TrimSpace(sb.String())
			}
		}
	}
	process := func(comm, cgroup string) {
		d := filepath.Join(proc, "300")
		_ = os.MkdirAll(d, 0o755)
		for f, s := range map[string]string{
			"stat":   "300 (" + comm + ") S 1 300 300 34816 300 0 0 0 0 0 0 0 0 0 20 0 1 0 77 0 0",
			"status": "Uid:\t0\t0\t0\t0\nNSpid:\t300\n",
			"cgroup": cgroup + "\n",
		} {
			if err := os.WriteFile(filepath.Join(d, f), []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	host := "0::/user.slice/session-1.scope"

	name := strings.TrimPrefix(post("/begin", "", ""), "ok\n")
	process("sh", host) // hasn't taken the name
	for _, p := range []string{"/check", "/recover/both"} {
		if got := post(p, name, "a brand new password"); !strings.HasPrefix(got, "error:") {
			t.Fatalf("%s without proof: %s", p, got)
		}
	}
	process("made-up-name-01", host)
	if got := post("/check", "made-up-name-01", ""); !strings.HasPrefix(got, "error:") {
		t.Fatalf("a name the panel didn't hand out: %s", got)
	}
	process(name, "0::/docker/"+strings.Repeat("a1", 32))
	if got := post("/recover/both", name, "a brand new password"); !strings.Contains(got, "container") {
		t.Fatalf("from a container: %s", got)
	}
	if code, _ := call(t, owner, "GET", u+"/me", "", false); code != 200 {
		t.Fatal("refused attempts must change nothing")
	}

	process(name, host)
	if got := post("/check", name, ""); got != "ok\nboss\non" {
		t.Fatalf("check: %q", got)
	}
	if got := post("/recover/both", name, "short"); !strings.Contains(got, "10 characters") {
		t.Fatalf("short password: %s", got)
	}
	if got := post("/recover/both", name, "a brand new password"); got != "ok" {
		t.Fatalf("recover: %s", got)
	}
	if got := post("/recover/both", name, "yet another password"); !strings.HasPrefix(got, "error:") {
		t.Fatalf("a finished recovery must not be repeatable: %s", got)
	}
	if code, _ := call(t, owner, "GET", u+"/me", "", false); code != 401 {
		t.Fatalf("old session after recovery: %d", code)
	}
	if code, _ := login(t, newClient(), u, "boss", "longenough1", ""); code != 401 {
		t.Fatal("old password still works")
	}
	c := newClient()
	if code, b := login(t, c, u, "boss", "a brand new password", ""); code != 200 {
		t.Fatalf("new password: %d %s", code, b)
	}
	if _, b := call(t, c, "GET", u+"/tokens", "", false); strings.Contains(b, `"ci"`) {
		t.Fatalf("tokens should be revoked: %s", b)
	}
	if _, b := call(t, c, "GET", u+"/audit", "", false); !strings.Contains(b, "recover owner account") {
		t.Fatalf("activity log: %s", b)
	}
}
