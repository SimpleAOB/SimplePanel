package api

// The web terminal: a shell in a running container, over a WebSocket.
//
// A shell sees everything its service can (environment variables, data),
// so it needs a signed-in browser session (never an API token), Deploy
// access to the project, and, for anyone but owners and admins, the "Open
// terminals" permission. Access is checked again every few seconds while
// the terminal is open. Opening and closing are written to the activity
// log; what is typed isn't, because it can contain passwords.
//
// Messages: binary frames carry terminal input and output as is. Text
// frames are JSON. From the browser: {"type":"resize","cols","rows"}. To
// it: {"type":"ready",...} once, and {"type":"end","message","kind"} last.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/SimpleAOB/SimplePanel/internal/deploy"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

const (
	termMaxPerUser   = 5
	termMaxTotal     = 20
	termMaxInput     = 64 << 10 // bytes per message; the browser splits pastes
	termWriteTimeout = 20 * time.Second
	termIdle         = 30 * time.Minute // without input or output
	termMaxOpen      = 12 * time.Hour
	termRecheck      = 5 * time.Second
)

// terminals keeps track of the open terminals.
type terminals struct {
	mu     sync.Mutex
	open   map[*termSession]int64 // -> user id
	closed bool
	wg     sync.WaitGroup

	recheck time.Duration // how often access is checked again
}

type termSession struct {
	end chan termEnd // buffered; only the first reason counts
}

type termEnd struct {
	Kind    string // exit, error, denied, idle, limit, shutdown, gone
	Message string
}

func (t *termSession) stop(kind, msg string) {
	select {
	case t.end <- termEnd{kind, msg}:
	default:
	}
}

func (t *terminals) add(uid int64) (*termSession, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("SimplePanel is restarting; try again in a moment")
	}
	mine := 0
	for _, id := range t.open {
		if id == uid {
			mine++
		}
	}
	if mine >= termMaxPerUser {
		return nil, errors.New("you already have " + strconv.Itoa(mine) + " terminals open; close one first")
	}
	if len(t.open) >= termMaxTotal {
		return nil, errors.New("too many terminals are open on this server; close one first")
	}
	if t.open == nil {
		t.open = map[*termSession]int64{}
	}
	ts := &termSession{end: make(chan termEnd, 1)}
	t.open[ts] = uid
	t.wg.Add(1)
	return ts, nil
}

func (t *terminals) remove(ts *termSession) {
	t.mu.Lock()
	delete(t.open, ts)
	t.mu.Unlock()
	t.wg.Done()
}

// CloseTerminals ends every open terminal and waits for that, or for ctx.
func (s *Server) CloseTerminals(ctx context.Context) {
	s.terms.mu.Lock()
	s.terms.closed = true
	for ts := range s.terms.open {
		ts.stop("shutdown", "SimplePanel is restarting. Reconnect in a moment.")
	}
	s.terms.mu.Unlock()
	done := make(chan struct{})
	go func() { s.terms.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// loadTerminalApp loads the {id} service and checks the caller may open a
// terminal in it.
func (s *Server) loadTerminalApp(w http.ResponseWriter, r *http.Request, u *store.User) (*store.App, bool) {
	if u.Token != nil {
		writeErr(w, 403, "API tokens can't open terminals; sign in to SimplePanel instead")
		return nil, false
	}
	a, ok := s.loadApp(w, r, u, store.LevelDeploy)
	if !ok {
		return nil, false
	}
	if !u.CanOpenTerminal() {
		writeErr(w, 403, "your account doesn't have the Open terminals permission; ask an admin")
		return nil, false
	}
	return a, true
}

// terminalInfo lists the containers a terminal can open in.
func (s *Server) terminalInfo(w http.ResponseWriter, r *http.Request, u *store.User) {
	a, ok := s.loadTerminalApp(w, r, u)
	if !ok {
		return
	}
	cs, err := s.deploy.TerminalContainers(r.Context(), a)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"containers": cs, "idleMinutes": int(termIdle.Minutes())})
}

// sameOrigin reports whether a browser sent r from the panel's own pages.
// WebSockets skip the X-SimplePanel check and CORS, and the session cookie
// is also sent by apps on sibling subdomains, so without this any app on
// this server could open a terminal as a signed-in visitor.
func sameOrigin(r *http.Request) bool {
	o, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || o.Host == "" || !strings.EqualFold(o.Host, r.Host) {
		return false
	}
	return o.Scheme == "https" || (o.Scheme == "http" && !isHTTPS(r))
}

func termSize(s string, def, lo, hi int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return min(max(n, lo), hi)
}

func (s *Server) terminalWS(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !sameOrigin(r) {
		writeErr(w, 403, "terminals only open from SimplePanel's own pages")
		return
	}
	a, ok := s.loadTerminalApp(w, r, u)
	if !ok {
		return
	}
	cookie, err := r.Cookie(cookieName(r))
	if err != nil {
		writeErr(w, 401, "not signed in")
		return
	}
	q := r.URL.Query()
	opt := deploy.TerminalOptions{Task: q.Get("container"), Shell: orEmpty(q.Get("shell"), "auto"), Root: q.Get("root") == "1",
		Cols: termSize(q.Get("cols"), 80, 2, 500), Rows: termSize(q.Get("rows"), 24, 2, 300)}
	if !deploy.ValidTerminalShell(opt.Shell) {
		writeErr(w, 400, `shell must be "auto", "bash" or "sh"`)
		return
	}
	// Origin was checked above, more strictly than Accept does.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept has answered
	}
	defer conn.CloseNow()
	conn.SetReadLimit(termMaxInput)

	// From here on errors go through the WebSocket: browsers don't show
	// scripts the response of a refused one.
	ts, err := s.terms.add(u.ID)
	if err != nil {
		termFinish(conn, termEnd{"limit", err.Error()})
		return
	}
	defer s.terms.remove(ts)
	s.runTerminal(conn, r, u, a, opt, ts, cookie.Value)
}

func (s *Server) runTerminal(conn *websocket.Conn, r *http.Request, u *store.User, a *store.App, opt deploy.TerminalOptions, ts *termSession, session string) {
	// The request's context ends with the connection; the clean-up below
	// has to outlive it.
	base := context.WithoutCancel(r.Context())
	octx, cancel := context.WithTimeout(base, 20*time.Second)
	t, err := s.deploy.OpenTerminal(octx, a, opt)
	cancel()
	args := map[string]any{"shell": opt.Shell}
	if opt.Root {
		args["root"] = true
	}
	if err != nil {
		s.logTerminal(base, u, a, "open terminal", args, err)
		termFinish(conn, termEnd{"error", err.Error()})
		return
	}
	args["copy"] = t.Container.Slot
	s.logTerminal(base, u, a, "open terminal", args, nil)
	start := time.Now()

	ctx, stop := context.WithCancel(base)
	defer stop()
	var last atomic.Int64
	touch := func() { last.Store(time.Now().UnixNano()) }
	touch()
	ready, _ := json.Marshal(map[string]any{"type": "ready", "container": t.Container})
	if err := termWrite(ctx, conn, websocket.MessageText, ready); err != nil {
		ts.stop("gone", "")
	}

	go s.termInput(ctx, conn, t, ts, touch)
	go s.termOutput(ctx, conn, a, t, ts, touch)
	go s.termWatch(ctx, conn, u.ID, a.ID, session, ts, start, &last)

	end := <-ts.end
	// End the shell before telling the browser: when access was taken
	// away, nothing more may be typed or shown.
	ectx, cancel := context.WithTimeout(base, 15*time.Second)
	t.End(ectx)
	cancel()
	s.logTerminal(base, u, a, "close terminal", map[string]any{"copy": t.Container.Slot, "seconds": int(time.Since(start).Seconds()), "reason": end.Kind}, nil)
	termFinish(conn, end)
}

// termInput passes what is typed on to the shell.
func (s *Server) termInput(ctx context.Context, conn *websocket.Conn, t *deploy.Terminal, ts *termSession, touch func()) {
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			ts.stop("gone", "")
			return
		}
		if typ == websocket.MessageBinary {
			touch()
			if _, err := t.Write(b); err != nil {
				return // the output side says why it ended
			}
			continue
		}
		var m struct {
			Type       string
			Cols, Rows int
		}
		if json.Unmarshal(b, &m) == nil && m.Type == "resize" && m.Cols >= 2 && m.Rows >= 2 {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = t.Resize(rctx, min(m.Cols, 500), min(m.Rows, 300))
			cancel()
		}
	}
}

// termOutput passes what the shell prints on to the browser.
func (s *Server) termOutput(ctx context.Context, conn *websocket.Conn, a *store.App, t *deploy.Terminal, ts *termSession, touch func()) {
	buf := make([]byte, 32<<10)
	for {
		n, err := t.Read(buf)
		if n > 0 {
			touch()
			if werr := termWrite(ctx, conn, websocket.MessageBinary, buf[:n]); werr != nil {
				ts.stop("gone", "")
				return
			}
		}
		if err != nil {
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			running, code, serr := t.State(sctx)
			cancel()
			switch {
			case serr != nil || running || code < 0 || (code > 128 && !s.containerUp(ctx, a, t)):
				ts.stop("exit", "The container stopped or was replaced.")
			case code == 0:
				ts.stop("exit", "The shell exited.")
			default:
				ts.stop("exit", "The shell exited with code "+strconv.Itoa(code)+".")
			}
			return
		}
	}
}

// containerUp reports whether the terminal's container still runs. When a
// container stops, its shell reports being killed.
func (s *Server) containerUp(ctx context.Context, a *store.App, t *deploy.Terminal) bool {
	select { // Docker notices the shell's end a little before the container's
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.deploy.TerminalUp(cctx, a, t)
}

// termWatch ends the terminal when it is forgotten or when the user may no
// longer have it: signed out, account removed, role or permission changed.
func (s *Server) termWatch(ctx context.Context, conn *websocket.Conn, uid, appID int64, session string, ts *termSession, start time.Time, last *atomic.Int64) {
	tick := time.NewTicker(s.terms.recheck)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !s.stillAllowed(ctx, uid, appID, session) {
			if ctx.Err() == nil {
				ts.stop("denied", "You no longer have access to this terminal.")
			}
			return
		}
		if time.Since(time.Unix(0, last.Load())) > termIdle {
			ts.stop("idle", "Closed because nothing happened for "+strconv.Itoa(int(termIdle.Minutes()))+" minutes.")
			return
		}
		if time.Since(start) > termMaxOpen {
			ts.stop("idle", "Closed after "+strconv.Itoa(int(termMaxOpen.Hours()))+" hours. Reconnect to go on.")
			return
		}
		if n%5 == 0 { // keeps proxies from dropping it and notices dead peers
			pctx, cancel := context.WithTimeout(ctx, termWriteTimeout)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				ts.stop("gone", "")
				return
			}
		}
	}
}

func (s *Server) stillAllowed(ctx context.Context, uid, appID int64, session string) bool {
	u, err := s.store.SessionUser(ctx, session)
	if err != nil || u.ID != uid || !u.CanOpenTerminal() {
		return false
	}
	a, err := s.store.App(ctx, appID)
	return err == nil && s.level(ctx, u, a.ProjectID) >= store.LevelDeploy
}

func termWrite(ctx context.Context, conn *websocket.Conn, typ websocket.MessageType, b []byte) error {
	wctx, cancel := context.WithTimeout(ctx, termWriteTimeout)
	defer cancel()
	return conn.Write(wctx, typ, b)
}

// termFinish says why the terminal ended and closes the connection.
func termFinish(conn *websocket.Conn, end termEnd) {
	if end.Kind != "gone" {
		b, _ := json.Marshal(map[string]string{"type": "end", "kind": end.Kind, "message": end.Message})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = conn.Write(ctx, websocket.MessageText, b)
		cancel()
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func (s *Server) logTerminal(ctx context.Context, u *store.User, a *store.App, action string, args map[string]any, err error) {
	b, _ := json.Marshal(args)
	e := &store.AuditEntry{Source: "ui", UserID: &u.ID, Username: u.Username, Action: action,
		Target: a.ProjectName + "/" + a.Name, Args: string(b), OK: err == nil}
	if err != nil {
		e.Error = truncate(err.Error(), 500)
	}
	if err := s.store.AddAudit(ctx, e); err != nil {
		s.log.Error("activity log", "err", err)
	}
}
