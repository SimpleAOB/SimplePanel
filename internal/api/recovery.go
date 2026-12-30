package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/SimpleAOB/SimplePanel/internal/hostproof"
	"github.com/SimpleAOB/SimplePanel/internal/notify"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// Owner recovery. The installer puts a simplepanel-recover command on the
// server; it talks to the panel over a Unix socket in the panel's data
// volume, which only root on the server can reach. This is deliberately not
// part of the HTTP API: no port, session, API token or AI can reach it.
//
// Being able to open the socket isn't enough. Every step also has to prove
// that it comes from a root terminal on the server (see hostproof), so
// running the command through docker exec or docker run is refused.
//
// The protocol is plain text, for a shell script to speak: replies start
// with "ok" or "error: ...".

const recoveryNonceTTL = 10 * time.Minute

type recovery struct {
	s       *Server
	procDir string

	mu     sync.Mutex
	nonces map[string]time.Time
}

// ServeRecovery listens on the socket until ctx ends. procDir is the
// server's /proc.
func (s *Server) ServeRecovery(ctx context.Context, socket, procDir string) error {
	_ = os.Remove(socket) // left by the previous container
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		ln.Close()
		return err
	}
	hs := &http.Server{Handler: s.recoveryHandler(procDir), ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10}
	go func() {
		<-ctx.Done()
		_ = hs.Close()
	}()
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("owner recovery socket", "err", err)
		}
	}()
	return nil
}

func (s *Server) recoveryHandler(procDir string) http.Handler {
	rec := &recovery{s: s, procDir: procDir, nonces: map[string]time.Time{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /begin", rec.begin)
	mux.HandleFunc("POST /check", rec.proven(rec.check))
	mux.HandleFunc("POST /recover/{what}", rec.proven(rec.recover))
	return mux
}

// begin hands out the random name the caller must give its own process.
func (rc *recovery) begin(w http.ResponseWriter, _ *http.Request) {
	n := store.RandomToken(8)[:hostproof.NonceLen]
	rc.mu.Lock()
	defer rc.mu.Unlock()
	for k, exp := range rc.nonces {
		if time.Now().After(exp) {
			delete(rc.nonces, k)
		}
	}
	if len(rc.nonces) >= 100 {
		clear(rc.nonces)
	}
	rc.nonces[n] = time.Now().Add(recoveryNonceTTL)
	fmt.Fprintf(w, "ok\n%s\n", n)
}

// proven runs h only for a caller that proves, right now, to be a root
// terminal on the server.
func (rc *recovery) proven(h func(http.ResponseWriter, *http.Request, *store.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		nonce := r.Header.Get("X-Recover-Name")
		pid, _ := strconv.Atoi(r.Header.Get("X-Recover-Pid"))
		rc.mu.Lock()
		exp, known := rc.nonces[nonce]
		rc.mu.Unlock()
		if !known || time.Now().After(exp) {
			fmt.Fprintln(w, "error: this took too long; run the command again")
			return
		}
		if err := hostproof.Check(rc.procDir, pid, nonce); err != nil {
			rc.s.log.Warn("owner recovery refused", "reason", err)
			fmt.Fprintln(w, "error:", err)
			return
		}
		owner, err := rc.s.store.Owner(r.Context())
		if errors.Is(err, store.ErrNotFound) {
			fmt.Fprintln(w, "error: there is no owner account yet; open SimplePanel in a browser to create it")
			return
		}
		if err != nil {
			rc.s.log.Error("owner recovery", "err", err)
			fmt.Fprintln(w, "error: SimplePanel couldn't read its database")
			return
		}
		h(w, r, owner)
	}
}

func (rc *recovery) check(w http.ResponseWriter, _ *http.Request, owner *store.User) {
	tf := "off"
	if owner.TwoFactor {
		tf = "on"
	}
	fmt.Fprintf(w, "ok\n%s\n%s\n", owner.Username, tf)
}

// recover sets a new password (the request body), turns off two-factor
// sign-in, or both.
func (rc *recovery) recover(w http.ResponseWriter, r *http.Request, owner *store.User) {
	s := rc.s
	what := r.PathValue("what")
	var hash, did string
	switch what {
	case "password", "both":
		b, err := io.ReadAll(io.LimitReader(r.Body, 1000))
		if err == nil {
			err = validPassword(string(b))
		}
		if err != nil {
			fmt.Fprintln(w, "error:", err)
			return
		}
		h, err := bcrypt.GenerateFromPassword(b, bcryptCost)
		if err != nil {
			fmt.Fprintln(w, "error: couldn't use that password")
			return
		}
		hash, did = string(h), "set a new password"
		if what == "both" {
			did += " and turned off two-factor sign-in"
		}
	case "twofactor":
		did = "turned off two-factor sign-in"
	default:
		fmt.Fprintln(w, "error: unknown action")
		return
	}
	if err := s.store.RecoverOwner(r.Context(), owner.ID, hash, what != "password"); err != nil {
		s.log.Error("owner recovery", "err", err)
		fmt.Fprintln(w, "error: SimplePanel couldn't save the change")
		return
	}
	rc.mu.Lock()
	delete(rc.nonces, r.Header.Get("X-Recover-Name"))
	rc.mu.Unlock()
	// Failed attempts that led here shouldn't keep the owner waiting.
	s.loginFails.Reset("")
	s.codeFails.Reset(codeKey(owner))
	s.log.Warn("owner account recovered from the server's terminal", "user", owner.Username, "did", did)
	if err := s.store.AddAudit(context.WithoutCancel(r.Context()), &store.AuditEntry{Source: "server", Username: "server terminal",
		Action: "recover owner account", Target: owner.Username + ": " + did, OK: true}); err != nil {
		s.log.Error("activity log", "err", err)
	}
	if s.notify != nil {
		s.notify.Send(notify.Event{Type: notify.OwnerRecovered, Level: "warning", Title: "Owner sign-in recovered on the server",
			Message: "Someone with root access used simplepanel-recover in a terminal on the server and " + did + " for " + owner.Username +
				". If that wasn't you, someone else has access to the server.", Link: "/#/settings/users"})
	}
	fmt.Fprintln(w, "ok")
}
