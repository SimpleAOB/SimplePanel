package logship

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// How often the shipper looks for new and stopped containers, how far back
// it catches up after the panel restarts, and how often it saves where it
// got to.
const (
	pollEvery       = 5 * time.Second
	maxCatchUp      = time.Hour
	checkpointEvery = 30 * time.Second
	checkpointKey   = "log_shipping_checkpoint"
)

// Shipper follows the logs of the containers that log destinations want
// and hands each line to those destinations' senders.
type Shipper struct {
	st  *store.Store
	dc  *docker.Client
	log *slog.Logger

	mu      sync.RWMutex
	senders map[int64]*sender
	host    string

	reload chan struct{}

	// Poll-loop state (only the loop touches these).
	tails    map[string]*tail     // container id -> its follower
	lastTS   map[string]time.Time // container id -> last line seen
	known    map[string]bool      // containers seen in an earlier poll
	finished map[string]bool      // stopped containers whose logs were all read
	pending  map[string]bool      // containers seen before they started
	apps     map[int64]appInfo
	appsAt   time.Time
	prevPoll time.Time
}

type appInfo struct {
	project, name string
	parent        int64
	ok            bool
}

type tail struct {
	cancel context.CancelFunc
	done   chan struct{}
	appID  int64
	follow bool
	last   time.Time // last line's time; read only after done is closed
}

// New returns a shipper; call Start to run it.
func New(st *store.Store, dc *docker.Client, log *slog.Logger) *Shipper {
	return &Shipper{st: st, dc: dc, log: log, senders: map[int64]*sender{}, reload: make(chan struct{}, 1),
		tails: map[string]*tail{}, lastTS: map[string]time.Time{}, known: map[string]bool{}, finished: map[string]bool{}, pending: map[string]bool{}, apps: map[int64]appInfo{}}
}

// Reload makes the shipper pick up changed destinations straight away.
func (s *Shipper) Reload() {
	select {
	case s.reload <- struct{}{}:
	default:
	}
}

// Start runs the shipper until ctx ends.
func (s *Shipper) Start(ctx context.Context) {
	go s.loop(ctx)
}

func (s *Shipper) loop(ctx context.Context) {
	resume := s.resumePoint(ctx)
	s.syncSenders(ctx)
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	cp := time.NewTicker(checkpointEvery)
	defer cp.Stop()
	first := true
	for {
		if s.active() {
			s.poll(ctx, first, resume)
			first = false
		} else {
			s.stopTails()
			s.prevPoll = time.Time{}
		}
		select {
		case <-ctx.Done():
			s.stopTails()
			s.saveCheckpoint()
			s.mu.Lock()
			for id, sn := range s.senders {
				sn.cancel()
				<-sn.done
				delete(s.senders, id)
			}
			s.mu.Unlock()
			return
		case <-s.reload:
			s.syncSenders(ctx)
			s.apps = map[int64]appInfo{}
		case <-cp.C:
			if s.active() {
				s.saveCheckpoint()
			}
		case <-t.C:
		}
	}
}

// resumePoint is where to pick up the logs of containers that were already
// running when the panel started: the last saved checkpoint, at most an
// hour back. Without one (first start), only new lines are sent.
func (s *Shipper) resumePoint(ctx context.Context) time.Time {
	v, _ := s.st.Setting(ctx, checkpointKey)
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil || sec <= 0 {
		return time.Now()
	}
	t := time.Unix(sec, 0)
	if time.Since(t) > maxCatchUp {
		t = time.Now().Add(-maxCatchUp)
	}
	return t
}

func (s *Shipper) saveCheckpoint() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.st.SetSetting(ctx, checkpointKey, strconv.FormatInt(time.Now().Unix(), 10))
}

func (s *Shipper) active() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.senders) > 0
}

// syncSenders starts, restarts and stops senders to match the saved
// destinations.
func (s *Shipper) syncSenders(ctx context.Context) {
	dests, err := s.st.LogDestinations(ctx)
	if err != nil {
		s.log.Warn("log shipping: loading destinations", "err", err)
		return
	}
	if s.host == "" {
		hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		h := s.dc.HostName(hctx)
		cancel()
		s.mu.Lock()
		s.host = h
		s.mu.Unlock()
	}
	want := map[int64]store.LogDestination{}
	for _, d := range dests {
		if d.Enabled {
			want[d.ID] = d
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sn := range s.senders {
		if d, ok := want[id]; ok && d.UpdatedAt == sn.dest.UpdatedAt {
			delete(want, id)
			continue
		}
		sn.cancel()
		<-sn.done
		delete(s.senders, id)
	}
	for id, d := range want {
		tr, err := newTransport(&d, s.host)
		sn := newSender(d, tr)
		if err != nil {
			sn.tr = nopTransport{}
			sn.fail(err)
		}
		sctx, cancel := context.WithCancel(ctx)
		sn.cancel = cancel
		s.senders[id] = sn
		go sn.run(sctx)
	}
}

type nopTransport struct{}

func (nopTransport) send(context.Context, []Entry) error {
	return permanentError{errors.New("the destination's settings are invalid")}
}
func (nopTransport) close() {}

// wants reports whether any destination takes this app's logs of a source.
func (s *Shipper) wants(appID, parentID int64, source string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sn := range s.senders {
		if sn.dest.WantsApp(appID, parentID) && sourceOK(&sn.dest, source) {
			return true
		}
	}
	return false
}

func sourceOK(d *store.LogDestination, source string) bool {
	switch source {
	case "build":
		return d.Builds
	case "cron":
		return d.Cron
	}
	return true
}

func (s *Shipper) dispatch(e Entry) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sn := range s.senders {
		if sn.dest.WantsApp(e.AppID, e.ParentID) && sourceOK(&sn.dest, e.Source) {
			sn.push(e)
		}
	}
}

func (s *Shipper) app(ctx context.Context, id int64) appInfo {
	if time.Since(s.appsAt) > 5*time.Minute {
		s.apps, s.appsAt = map[int64]appInfo{}, time.Now()
	}
	if a, ok := s.apps[id]; ok {
		return a
	}
	var info appInfo
	if a, err := s.st.App(ctx, id); err == nil {
		info = appInfo{project: a.ProjectName, name: a.Name, parent: a.ParentAppID, ok: true}
		s.apps[id] = info
	} else if errors.Is(err, store.ErrNotFound) {
		s.apps[id] = info // deleted app: remember, so we don't look it up again
	}
	return info
}

// poll matches the containers on the server against what the destinations
// want: it follows new ones, stops following unwanted ones, and reads the
// whole output of containers that started and stopped between two polls
// (an app that crashes on start is exactly what people want to see).
func (s *Shipper) poll(ctx context.Context, first bool, resume time.Time) {
	lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	cs, err := s.dc.LabeledContainers(lctx, "simplepanel.app")
	cancel()
	if err != nil {
		return // Docker is busy or down; try again next time
	}
	now := time.Now()
	present := map[string]bool{}
	for _, c := range cs {
		present[c.ID] = true
		appID := c.AppLabel()
		info := s.app(ctx, appID)
		wanted := info.ok && s.wants(appID, info.parent, "app")
		running := c.State == "running" || c.State == "restarting"
		tl := s.tails[c.ID]
		if tl != nil {
			select {
			case <-tl.done: // stream ended
				delete(s.tails, c.ID)
				if !tl.last.IsZero() {
					s.lastTS[c.ID] = tl.last
				}
				if !tl.follow || !running {
					s.finished[c.ID] = true // a follow stream ends when the container stops
				}
				tl = nil
			default:
			}
		}
		if s.finished[c.ID] {
			continue
		}
		if c.State == "created" {
			// Not started yet: Swarm creates a task's container first and
			// starts it a moment later. Read it from its first line then.
			if !s.known[c.ID] || s.pending[c.ID] {
				s.pending[c.ID] = true
			}
			continue
		}
		if !wanted {
			if tl != nil {
				tl.cancel()
				delete(s.tails, c.ID)
			}
			s.known[c.ID] = true
			delete(s.lastTS, c.ID)
			continue
		}
		if tl != nil {
			continue
		}
		created := time.Unix(c.Created, 0)
		var since time.Time
		switch {
		case s.pending[c.ID]:
			since = time.Time{}
			delete(s.pending, c.ID)
		case !s.lastTS[c.ID].IsZero():
			since = s.lastTS[c.ID].Add(time.Nanosecond) // the stream broke: carry on
		case s.known[c.ID]:
			since = now // a destination just started wanting it
		case first:
			since = resume
			if created.After(resume) {
				since = time.Time{}
			}
		case !s.prevPoll.IsZero() && created.After(s.prevPoll.Add(-pollEvery)):
			since = time.Time{} // new since the last poll: from its first line
		default:
			since = now
		}
		s.known[c.ID] = true
		if !running {
			// Stopped: read what it logged once, unless that was before the
			// window we cover.
			if since.Equal(now) {
				s.finished[c.ID] = true
				continue
			}
		}
		s.startTail(ctx, c, appID, info, since, running)
	}
	for id, tl := range s.tails {
		if !present[id] {
			tl.cancel()
			delete(s.tails, id)
		}
	}
	for id := range s.known {
		if !present[id] {
			delete(s.known, id)
			delete(s.lastTS, id)
			delete(s.finished, id)
			delete(s.pending, id)
		}
	}
	s.prevPoll = now
	s.mu.Lock()
	counts := map[int64]int{}
	seen := map[int64]map[int64]bool{}
	for _, tl := range s.tails {
		info := s.apps[tl.appID]
		for id, sn := range s.senders {
			if sn.dest.WantsApp(tl.appID, info.parent) {
				if seen[id] == nil {
					seen[id] = map[int64]bool{}
				}
				if !seen[id][tl.appID] {
					seen[id][tl.appID] = true
					counts[id]++
				}
			}
		}
	}
	for id, sn := range s.senders {
		sn.mu.Lock()
		sn.st.Services = counts[id]
		sn.mu.Unlock()
	}
	s.mu.Unlock()
}

func (s *Shipper) stopTails() {
	for id, tl := range s.tails {
		tl.cancel()
		<-tl.done
		delete(s.tails, id)
	}
}

func (s *Shipper) startTail(ctx context.Context, c docker.LogContainer, appID int64, info appInfo, since time.Time, follow bool) {
	tctx, cancel := context.WithCancel(ctx)
	tl := &tail{cancel: cancel, done: make(chan struct{}), appID: appID, follow: follow}
	s.tails[c.ID] = tl
	short := c.ID
	if len(short) > 12 {
		short = short[:12]
	}
	base := Entry{Source: "app", Project: info.project, Service: info.name, AppID: appID, ParentID: info.parent, Container: short}
	go func() {
		defer close(tl.done)
		rc, err := s.dc.ContainerLogStream(tctx, c.ID, follow, since)
		if err != nil {
			return
		}
		defer rc.Close()
		stop := context.AfterFunc(tctx, func() { rc.Close() })
		defer stop()
		var last time.Time
		readLogStream(rc, func(stream, line string) {
			e := base
			e.Stream = stream
			e.Time, e.Line = splitTimestamp(line)
			if e.Time.IsZero() {
				e.Time = time.Now()
			} else {
				last = e.Time
			}
			e.Line = clipLine(e.Line)
			s.dispatch(e)
		})
		tl.last = last
	}()
}

// splitTimestamp separates the RFC 3339 timestamp Docker puts in front of
// each line (timestamps=1).
func splitTimestamp(line string) (time.Time, string) {
	ts, rest, ok := strings.Cut(line, " ")
	if !ok && len(line) >= 20 {
		ts, rest = line, ""
	}
	if len(ts) < 20 || ts[4] != '-' || ts[10] != 'T' {
		return time.Time{}, line
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, line
	}
	return t, rest
}

// readLogStream splits Docker's log stream into lines, calling fn for each
// with its stream name. It handles both the multiplexed format and the raw
// format of TTY containers.
func readLogStream(r io.Reader, fn func(stream, line string)) {
	br := bufio.NewReaderSize(r, 64<<10)
	hdr, err := br.Peek(8)
	if err != nil && len(hdr) == 0 {
		return
	}
	if len(hdr) < 8 || hdr[0] > 2 || hdr[1] != 0 || hdr[2] != 0 || hdr[3] != 0 {
		readLines(br, func(l string) { fn("stdout", l) })
		return
	}
	var partial [3]strings.Builder
	h := make([]byte, 8)
	frame := make([]byte, 0, 4096)
	for {
		if _, err := io.ReadFull(br, h); err != nil {
			break
		}
		n := int(binary.BigEndian.Uint32(h[4:]))
		kind := h[0]
		if kind > 2 {
			kind = 1
		}
		if n > 1<<20 { // never buffer a giant frame: skip it
			if _, err := io.CopyN(io.Discard, br, int64(n)); err != nil {
				break
			}
			continue
		}
		if cap(frame) < n {
			frame = make([]byte, n)
		}
		frame = frame[:n]
		if _, err := io.ReadFull(br, frame); err != nil {
			break
		}
		name := "stdout"
		if kind == 2 {
			name = "stderr"
		}
		b := &partial[kind]
		data := string(frame)
		for {
			i := strings.IndexByte(data, '\n')
			if i < 0 {
				if b.Len() < maxLine*2 {
					b.WriteString(data)
				}
				break
			}
			b.WriteString(data[:i])
			fn(name, b.String())
			b.Reset()
			data = data[i+1:]
		}
	}
	for k := range partial {
		if partial[k].Len() > 0 {
			name := "stdout"
			if k == 2 {
				name = "stderr"
			}
			fn(name, partial[k].String())
		}
	}
}

func readLines(br *bufio.Reader, fn func(string)) {
	var b strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		if b.Len() < maxLine*2 {
			b.Write(chunk)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if b.Len() > 0 {
			fn(strings.TrimRight(b.String(), "\r\n"))
			b.Reset()
		}
		if err != nil {
			return
		}
	}
}

// ShipText sends the lines of a finished build log or cron run to the
// destinations that want them. source is "build" or "cron".
func (s *Shipper) ShipText(app *store.App, source, job, text string) {
	if !s.wants(app.ID, app.ParentAppID, source) || strings.TrimSpace(text) == "" {
		return
	}
	now := time.Now()
	i := 0
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		e := Entry{Time: now.Add(time.Duration(i) * time.Microsecond), Line: clipLine(line), Stream: "stdout", Source: source,
			Project: app.ProjectName, Service: app.Name, AppID: app.ID, ParentID: app.ParentAppID, Job: job}
		if source == "build" && strings.HasPrefix(line, "==> Deployment failed") {
			e.Stream = "stderr"
		}
		s.dispatch(e)
		i++
	}
}

// Statuses reports each running destination's status by id.
func (s *Shipper) Statuses() map[int64]Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[int64]Status, len(s.senders))
	for id, sn := range s.senders {
		out[id] = sn.status()
	}
	return out
}

// Test sends one line to a destination right away and reports the result.
func (s *Shipper) Test(ctx context.Context, d *store.LogDestination, by string) error {
	s.mu.RLock()
	host := s.host
	s.mu.RUnlock()
	if host == "" {
		host = s.dc.HostName(ctx)
	}
	tr, err := newTransport(d, host)
	if err != nil {
		return err
	}
	defer tr.close()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err = tr.send(ctx, []Entry{{Time: time.Now(), Line: "SimplePanel test message: log shipping to " + d.Name + " works (sent by " + by + ")",
		Stream: "stdout", Source: "test", Project: "simplepanel", Service: "panel"}})
	var perm permanentError
	if errors.As(err, &perm) {
		return perm.error
	}
	return err
}
