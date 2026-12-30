package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/store"
	"github.com/SimpleAOB/SimplePanel/internal/twofactor"
)

// Two-factor sign-in: a code from an authenticator app, or a one-time
// backup code, on top of the password. Users turn it on for themselves;
// admins can turn it off for a user who lost their phone, and the owner
// uses the recovery command on the server (see recovery.go).

const wrongCode = "that code isn't right, or was already used; wait for the next one and check that your phone's clock is correct"

var errCodeLimit = errors.New("too many wrong codes, try again in 15 minutes")

func codeKey(u *store.User) string { return strconv.FormatInt(u.ID, 10) }

// checkCode verifies and uses up a two-factor or backup code. Wrong codes
// are limited per user, not per address: a code only has a million values,
// and whoever gets here already knows the password.
func (s *Server) checkCode(r *http.Request, u *store.User, input string) error {
	if !s.codeFails.Allow(codeKey(u)) {
		return errCodeLimit
	}
	code, wrong := twofactor.Clean(input), errors.New(wrongCode)
	var err error
	if twofactor.IsAppCode(code) {
		secret, serr := s.store.TwoFactorSecret(r.Context(), u.ID)
		if serr != nil {
			return serr
		}
		step, ok := twofactor.Match(secret, code, time.Now())
		if !ok {
			return wrong
		}
		err = s.store.UseTwoFactorStep(r.Context(), u.ID, step)
	} else {
		err = s.store.UseBackupCode(r.Context(), u.ID, code)
	}
	if errors.Is(err, store.ErrConflict) {
		return wrong
	}
	if err == nil {
		s.codeFails.Reset(codeKey(u))
	}
	return err
}

// loginSecondFactor finishes a sign-in whose password was right. Without a
// code it asks for one; no session exists until the code is right too.
func (s *Server) loginSecondFactor(w http.ResponseWriter, r *http.Request, u *store.User, key, code string) bool {
	refuse := func(status int, msg string) {
		writeJSON(w, status, map[string]string{"error": msg, "code": "two_factor"})
	}
	if code == "" {
		s.loginFails.Undo(key) // not a failed attempt
		refuse(401, "enter the code from your authenticator app")
		return false
	}
	switch err := s.checkCode(r, u, code); {
	case err == nil:
		return true
	case errors.Is(err, errCodeLimit):
		refuse(429, err.Error())
	default:
		s.log.Warn("wrong two-factor code", "user", u.Username, "ip", clientIP(r))
		refuse(401, wrongCode)
	}
	return false
}

// confirmPassword checks the signed-in user's password before a change to
// their sign-in, so an unlocked browser alone isn't enough.
func (s *Server) confirmPassword(w http.ResponseWriter, r *http.Request, u *store.User, password string) bool {
	if !s.loginLimit.Allow("pw:" + rateIP(r)) {
		writeErr(w, 429, "too many attempts, try again later")
		return false
	}
	hash, err := s.store.UserPasswordHash(r.Context(), u.ID)
	if err != nil {
		s.storeErr(w, err)
		return false
	}
	ok, err := checkPasswordWait([]byte(hash), password, 10*time.Second)
	if err != nil {
		writeErr(w, 503, err.Error())
		return false
	}
	if !ok {
		writeErr(w, 400, "your password is wrong")
	}
	return ok
}

func (s *Server) getTwoFactor(w http.ResponseWriter, r *http.Request, u *store.User) {
	n, err := s.store.BackupCodesLeft(r.Context(), u.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"enabled": u.TwoFactor, "backupCodesLeft": n})
}

type twoFactorInput struct {
	Password string `json:"password"`
	Code     string `json:"code"`
}

// setupTwoFactor makes a new secret and shows it as a QR code. Nothing
// changes for sign-in until enableTwoFactor confirms a code.
func (s *Server) setupTwoFactor(w http.ResponseWriter, r *http.Request, u *store.User) {
	var in twoFactorInput
	if !readJSON(w, r, &in) || !s.confirmPassword(w, r, u, in.Password) {
		return
	}
	secret := twofactor.NewSecret()
	if err := s.store.SetPendingTwoFactor(r.Context(), u.ID, secret); errors.Is(err, store.ErrConflict) {
		writeErr(w, 409, "two-factor sign-in is already on")
		return
	} else if err != nil {
		s.storeErr(w, err)
		return
	}
	uri := twofactor.URI(secret, u.Username+"@"+r.Host)
	qr, err := twofactor.NewQR(uri)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"secret": secret, "uri": uri, "qr": qr})
}

// enableTwoFactor turns it on once a code shows the app is set up, and
// returns the backup codes, which are never shown again.
func (s *Server) enableTwoFactor(w http.ResponseWriter, r *http.Request, u *store.User) {
	var in twoFactorInput
	if !readJSON(w, r, &in) {
		return
	}
	if !s.codeFails.Allow(codeKey(u)) {
		writeErr(w, 429, errCodeLimit.Error())
		return
	}
	secret, err := s.store.TwoFactorSecret(r.Context(), u.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	step, ok := twofactor.Match(secret, twofactor.Clean(in.Code), time.Now())
	if !ok {
		writeErr(w, 400, "that code isn't right; check that your phone's clock is correct and try the next one")
		return
	}
	codes := twofactor.NewBackupCodes()
	if err := s.store.EnableTwoFactor(r.Context(), u.ID, secret, step, cleanCodes(codes)); errors.Is(err, store.ErrConflict) {
		writeErr(w, 409, "two-factor sign-in is already on, or was set up again in another window")
		return
	} else if err != nil {
		s.storeErr(w, err)
		return
	}
	s.codeFails.Reset(codeKey(u))
	s.signOutOthers(r, u)
	s.log.Info("two-factor sign-in turned on", "user", u.Username)
	writeJSON(w, 200, map[string]any{"backupCodes": codes})
}

// confirmBoth checks the password and a code for changes to an active
// second factor.
func (s *Server) confirmBoth(w http.ResponseWriter, r *http.Request, u *store.User) bool {
	var in twoFactorInput
	if !readJSON(w, r, &in) {
		return false
	}
	if !u.TwoFactor {
		writeErr(w, 409, "two-factor sign-in is off")
		return false
	}
	if !s.confirmPassword(w, r, u, in.Password) {
		return false
	}
	if err := s.checkCode(r, u, in.Code); errors.Is(err, errCodeLimit) {
		writeErr(w, 429, err.Error())
		return false
	} else if err != nil {
		writeErr(w, 400, wrongCode)
		return false
	}
	return true
}

func (s *Server) disableTwoFactor(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !s.confirmBoth(w, r, u) {
		return
	}
	if err := s.store.DisableTwoFactor(r.Context(), u.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.log.Info("two-factor sign-in turned off", "user", u.Username)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) newBackupCodes(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !s.confirmBoth(w, r, u) {
		return
	}
	codes := twofactor.NewBackupCodes()
	if err := s.store.ReplaceBackupCodes(r.Context(), u.ID, cleanCodes(codes)); err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"backupCodes": codes})
}

// removeUserTwoFactor lets an admin help a user who lost their phone. The
// owner's can't be turned off here.
func (s *Server) removeUserTwoFactor(w http.ResponseWriter, r *http.Request, u *store.User) {
	t, ok := s.targetUser(w, r, u)
	if !ok {
		return
	}
	if err := s.store.DisableTwoFactor(r.Context(), t.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	_ = s.store.DeleteUserSessions(r.Context(), t.ID, "")
	s.codeFails.Reset(codeKey(t))
	s.log.Info("two-factor sign-in turned off by an admin", "user", t.Username, "by", u.Username)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) signOutOthers(r *http.Request, u *store.User) {
	if c, err := r.Cookie(cookieName(r)); err == nil {
		_ = s.store.DeleteUserSessions(r.Context(), u.ID, c.Value)
	}
}

func cleanCodes(codes []string) []string {
	out := make([]string, len(codes))
	for i, c := range codes {
		out[i] = twofactor.Clean(c)
	}
	return out
}
