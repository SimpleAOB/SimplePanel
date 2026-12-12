package logship

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// Queue and batch limits. They bound the memory log shipping can use per
// destination (a few MB), which matters on 1 GB servers: when a
// destination is down or too slow, the oldest lines are dropped.
const (
	maxQueueLines = 5000
	maxQueueBytes = 4 << 20
	maxBatchLines = 1000
	maxBatchBytes = 1 << 20
	flushEvery    = time.Second
	maxBackoff    = time.Minute
)

// Status is how a destination is doing since the panel started.
type Status struct {
	State       string `json:"state"` // "off" | "waiting" | "ok" | "error"
	Sent        uint64 `json:"sent"`
	Dropped     uint64 `json:"dropped"`
	Queued      int    `json:"queued"`
	LastSent    int64  `json:"lastSent,omitempty"`
	LastError   string `json:"lastError,omitempty"`
	LastErrorAt int64  `json:"lastErrorAt,omitempty"`
	Services    int    `json:"services"` // services whose logs are followed now
}

type sender struct {
	dest store.LogDestination
	tr   transport

	mu         sync.Mutex
	queue      []Entry
	queueBytes int
	removed    uint64 // entries ever taken off the front of the queue
	st         Status
	wake       chan struct{}

	cancel context.CancelFunc
	done   chan struct{}
}

func newSender(d store.LogDestination, tr transport) *sender {
	return &sender{dest: d, tr: tr, wake: make(chan struct{}, 1), done: make(chan struct{}), st: Status{State: "waiting"}}
}

func (s *sender) push(e Entry) {
	s.mu.Lock()
	s.queue = append(s.queue, e)
	s.queueBytes += e.size()
	for len(s.queue) > maxQueueLines || s.queueBytes > maxQueueBytes {
		s.queueBytes -= s.queue[0].size()
		s.queue[0] = Entry{}
		s.queue = s.queue[1:]
		s.removed++
		s.st.Dropped++
	}
	full := len(s.queue) >= maxBatchLines
	s.mu.Unlock()
	if full {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// next returns the next batch without removing it from the queue, and
// the queue position it starts at.
func (s *sender) next() ([]Entry, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, size := 0, 0
	for n < len(s.queue) && n < maxBatchLines {
		size += s.queue[n].size()
		if size > maxBatchBytes && n > 0 {
			break
		}
		n++
	}
	return append([]Entry(nil), s.queue[:n]...), s.removed
}

// ack takes a batch off the queue once it was sent (or dropped after a
// permanent error). Lines dropped for space while it was being sent
// already left the front of the queue, so they are skipped.
func (s *sender) ack(batch []Entry, at uint64, sent bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(batch) - int(s.removed-at)
	if n > len(s.queue) {
		n = len(s.queue)
	}
	for i := 0; i < n; i++ {
		s.queueBytes -= s.queue[i].size()
		s.queue[i] = Entry{}
	}
	if n > 0 {
		s.queue = s.queue[n:]
		s.removed += uint64(n)
	}
	if len(s.queue) == 0 {
		s.queue = nil // let the backing array go
	}
	if sent {
		s.st.Sent += uint64(len(batch))
		s.st.LastSent = time.Now().Unix()
		s.st.State = "ok"
	} else if n > 0 {
		s.st.Dropped += uint64(n)
	}
	if err != nil {
		s.fail(err)
	}
}

func (s *sender) fail(err error) {
	s.st.State = "error"
	s.st.LastError = err.Error()
	s.st.LastErrorAt = time.Now().Unix()
}

func (s *sender) run(ctx context.Context) {
	defer close(s.done)
	defer s.tr.close()
	t := time.NewTicker(flushEvery)
	defer t.Stop()
	backoff := time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			s.flush()
			return
		case <-t.C:
		case <-s.wake:
		}
		for {
			batch, at := s.next()
			if len(batch) == 0 {
				break
			}
			sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := s.tr.send(sctx, batch)
			cancel()
			if err == nil {
				s.ack(batch, at, true, nil)
				backoff = 0
				continue
			}
			if ctx.Err() != nil {
				return
			}
			var perm permanentError
			if errors.As(err, &perm) {
				s.ack(batch, at, false, perm.error)
				continue
			}
			s.mu.Lock()
			s.fail(err)
			s.mu.Unlock()
			// Keep the batch and try again later; the queue drops the oldest
			// lines if it fills up meanwhile.
			if backoff == 0 {
				backoff = 2 * time.Second
			} else if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
	}
}

// flush makes one last quick attempt to send what is queued (on shutdown
// or when the destination changes).
func (s *sender) flush() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		batch, at := s.next()
		if len(batch) == 0 || s.tr.send(ctx, batch) != nil {
			return
		}
		s.ack(batch, at, true, nil)
	}
}

func (s *sender) status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	st.Queued = len(s.queue)
	return st
}
