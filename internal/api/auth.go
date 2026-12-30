package api

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/SimpleAOB/SimplePanel/internal/deploy"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

const bcryptCost = 12

// dummyHash is compared against when a username doesn't exist, so login
// timing doesn't reveal which usernames are valid.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("simplepanel-dummy-password"), bcryptCost)

// bcryptSlots bounds how many password checks run at once. Each takes a
// few hundred milliseconds of CPU; on a 1-core server a flood of sign-in
// attempts from many addresses would otherwise starve the apps.
var bcryptSlots = make(chan struct{}, 2)

// errBusy means too many password checks are waiting: the caller answers
// "try again" instead of queueing without limit.
var errBusy = errors.New("the server is busy checking other sign-ins, try again in a moment")

// checkPasswordWait is checkPassword that gives up with errBusy if no slot
// frees up within wait.
func checkPasswordWait(hash []byte, password string, wait time.Duration) (bool, error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case bcryptSlots <- struct{}{}:
	case <-t.C:
		return false, errBusy
	}
	defer func() { <-bcryptSlots }()
	return bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil, nil
}

// loginsInFlight allows one password check at a time per address, so
// parallel requests can't run more guesses than the failure limit allows
// or hog the shared bcrypt slots.
var loginsInFlight = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

// startLogin claims key's slot, waiting a moment for an earlier sign-in
// from the same address (a double click, a shared office address).
func startLogin(key string) bool {
	for i := 0; ; i++ {
		loginsInFlight.Lock()
		if !loginsInFlight.m[key] {
			loginsInFlight.m[key] = true
			loginsInFlight.Unlock()
			return true
		}
		loginsInFlight.Unlock()
		if i >= 30 {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func endLogin(key string) {
	loginsInFlight.Lock()
	delete(loginsInFlight.m, key)
	loginsInFlight.Unlock()
}

func validPassword(p string) error {
	if len(p) < 10 {
		return errors.New("password must be at least 10 characters")
	}
	if len(p) > 72 {
		return errors.New("password must be at most 72 bytes")
	}
	return nil
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	tok, err := s.store.CreateSession(r.Context(), userID, sessionTTL)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName(r), Value: tok, Path: "/", HttpOnly: true, Secure: isHTTPS(r),
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds()),
	})
	return nil
}

// hasBearer reports whether the request carries an API token.
func hasBearer(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// sessionOnly lists requests API tokens may not make: signing out, and
// managing users, tokens, Git connections and secrets, which could hand
// out more access than the token has.
var sessionOnly = map[string]bool{
	"POST /api/logout":                        true,
	"POST /api/me/password":                   true,
	"GET /api/me/2fa":                         true,
	"POST /api/me/2fa/setup":                  true,
	"POST /api/me/2fa/enable":                 true,
	"POST /api/me/2fa/disable":                true,
	"POST /api/me/2fa/codes":                  true,
	"DELETE /api/users/{id}/2fa":              true,
	"POST /api/tokens":                        true,
	"DELETE /api/tokens/{id}":                 true,
	"POST /api/users":                         true,
	"PUT /api/users/{id}":                     true,
	"DELETE /api/users/{id}":                  true,
	"POST /api/users/{id}/reset":              true,
	"POST /api/backups/destinations/{id}/key": true,
	// Backup destinations and panel backup schedules decide where the
	// panel's database (every secret) is sent and with which passphrase.
	"POST /api/backups/destinations":      true,
	"PUT /api/backups/destinations/{id}":  true,
	"POST /api/backups/destinations/test": true,
	"POST /api/backups/panel/jobs":        true,
	// A new deploy webhook URL is a secret too.
	"POST /api/apps/{id}/webhook/rotate": true,
	// A shell in a container can read every secret of its service.
	"GET /api/apps/{id}/terminal":    true,
	"GET /api/apps/{id}/terminal/ws": true,
	"POST /api/git/github/manifest":  true,
	"POST /api/git/gitlab":           true,
	"PUT /api/git/providers/{id}":    true,
	"DELETE /api/git/providers/{id}": true,
}

// tokenUser authenticates an API token for the REST API. Tokens made for
// AI assistants (without API access) only work on /mcp.
func (s *Server) tokenUser(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	ip := rateIP(r)
	if s.mcpAuthLimit.Blocked(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many failed attempts, try again later")
		return nil, false
	}
	tok, u, err := s.mcpToken(r)
	if err != nil {
		s.mcpAuthLimit.Allow(ip)
		w.Header().Set("WWW-Authenticate", `Bearer realm="SimplePanel"`)
		writeErr(w, 401, "invalid API token")
		return nil, false
	}
	if !tok.API {
		writeErr(w, 403, "this token is for AI assistants (MCP) only; create a token with API access in Settings → API & CLI")
		return nil, false
	}
	if sessionOnly[r.Pattern] {
		writeErr(w, 403, "API tokens can't do this; sign in to SimplePanel instead")
		return nil, false
	}
	return u, true
}

func (s *Server) requireAuth(h func(http.ResponseWriter, *http.Request, *store.User)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var u *store.User
		if hasBearer(r) {
			var ok bool
			if u, ok = s.tokenUser(w, r); !ok {
				return
			}
		} else {
			c, err := r.Cookie(cookieName(r))
			if err != nil || c.Value == "" {
				writeErr(w, 401, "not signed in")
				return
			}
			u, err = s.store.SessionUser(r.Context(), c.Value)
			if err != nil {
				writeErr(w, 401, "not signed in")
				return
			}
		}
		if _, logged := activityActions[r.Pattern]; !logged {
			h(w, r, u)
			return
		}
		target := s.activityTarget(r)
		sw := &statusWriter{ResponseWriter: w}
		h(sw, r, u)
		s.recordActivity(r, u, target, sw.code)
	})
}

func (s *Server) getSetup(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.UserCount(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := map[string]any{"needsSetup": n == 0, "needsCode": n == 0 && setupCode() != ""}
	if b := s.publicBranding(r.Context()); b != nil {
		out["branding"] = b
	}
	writeJSON(w, 200, out)
}

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Code     string `json:"code"` // setup code, see setupCode
	OTP      string `json:"otp"`  // two-factor or backup code, for sign-in
}

// setupCode is the one-time code the installer prints. Until the admin
// account exists, anyone who can reach the panel could claim the server
// (and with it Docker, which is root on the host); the code means only
// the person who ran the installer can. Installs made before the code
// existed have none and work as before.
func setupCode() string { return strings.TrimSpace(os.Getenv("SP_SETUP_CODE")) }

func (s *Server) postSetup(w http.ResponseWriter, r *http.Request) {
	if !s.loginLimit.Allow("setup:" + rateIP(r)) {
		writeErr(w, 429, "too many attempts, try again later")
		return
	}
	var c credentials
	if !readJSON(w, r, &c) {
		return
	}
	if want := setupCode(); want != "" && subtle.ConstantTimeCompare([]byte(strings.ToUpper(strings.TrimSpace(c.Code))), []byte(strings.ToUpper(want))) != 1 {
		writeErr(w, 403, "wrong setup code; it's in the installer's output")
		return
	}
	c.Username = strings.TrimSpace(strings.ToLower(c.Username))
	if err := deploy.ValidName(c.Username); err != nil {
		writeErr(w, 400, "username: "+err.Error())
		return
	}
	if err := validPassword(c.Password); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(c.Password), bcryptCost)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	u, err := s.store.CreateFirstUser(r.Context(), c.Username, string(hash))
	if errors.Is(err, store.ErrConflict) {
		writeErr(w, 409, "setup is already complete")
		return
	}
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.setSession(w, r, u.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.log.Info("admin account created", "user", u.Username)
	writeJSON(w, 201, u)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	// Only failed attempts count, per address. There is deliberately no
	// server-wide limit: one would let anyone lock the owner out by
	// guessing from a few addresses. bcrypt's CPU cost is bounded by
	// checkPassword instead.
	ip := rateIP(r)
	key := "login:" + ip
	if s.loginFails.Blocked(key) {
		writeErr(w, 429, "too many failed attempts, try again in a few minutes")
		return
	}
	var c credentials
	if !readJSON(w, r, &c) {
		return
	}
	if !startLogin(key) {
		writeErr(w, 429, "another sign-in from your address is still being checked; try again in a moment")
		return
	}
	defer endLogin(key)
	// Count the attempt before checking the password, so the limit holds
	// however requests are timed; a correct password takes it back.
	if !s.loginFails.Allow(key) {
		writeErr(w, 429, "too many failed attempts, try again in a few minutes")
		return
	}
	check := func(hash []byte) bool {
		ok, err := checkPasswordWait(hash, c.Password, 10*time.Second)
		if errors.Is(err, errBusy) {
			s.loginFails.Undo(key)
			writeErr(w, 503, err.Error())
			return false
		}
		if !ok {
			s.log.Warn("failed login", "ip", clientIP(r))
			writeErr(w, 401, "wrong username or password")
		}
		return ok
	}
	u, hash, err := s.store.UserByName(r.Context(), strings.TrimSpace(strings.ToLower(c.Username)))
	if err != nil || hash == "" { // unknown, or invited and hasn't set a password yet
		if check(dummyHash) {
			writeErr(w, 401, "wrong username or password")
		}
		return
	}
	if !check([]byte(hash)) {
		return
	}
	if u.TwoFactor && !s.loginSecondFactor(w, r, u, key, c.OTP) {
		return
	}
	s.loginFails.Undo(key)
	if err := s.setSession(w, r, u.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, u)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, _ *store.User) {
	// Logged out sessions only; API tokens are refused before getting here.
	if c, err := r.Cookie(cookieName(r)); err == nil {
		_ = s.store.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName(r), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteStrictMode})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, u)
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, u *store.User) {
	if u.Scope != "" {
		writeErr(w, 403, "not available to API tokens")
		return
	}
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if !s.loginLimit.Allow("pw:" + rateIP(r)) {
		writeErr(w, 429, "too many attempts, try again later")
		return
	}
	hash, err := s.store.UserPasswordHash(r.Context(), u.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(body.Current)) != nil {
		writeErr(w, 400, "current password is wrong")
		return
	}
	if err := validPassword(body.New); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	nh, err := bcrypt.GenerateFromPassword([]byte(body.New), bcryptCost)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.store.SetUserPassword(r.Context(), u.ID, string(nh)); err != nil {
		s.storeErr(w, err)
		return
	}
	// Sign out every other session.
	c, _ := r.Cookie(cookieName(r))
	_ = s.store.DeleteUserSessions(r.Context(), u.ID, c.Value)
	writeJSON(w, 200, map[string]bool{"ok": true})
}
