package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"sync"

	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// BuildSettings are the server-wide limits on image builds, as saved. 0
// always means automatic.
type BuildSettings struct {
	// CPUs caps the processor cores a build may use, e.g. 1.5. Automatic:
	// all of them while they are idle.
	CPUs float64 `json:"cpus"`
	// MemoryMB caps a build's memory. Automatic: what services may use, at
	// least 512 MB.
	MemoryMB int `json:"memoryMb"`
	// Minutes is how long a build may take. Automatic: 30.
	Minutes int `json:"minutes"`
	// Concurrent is how many builds run at once. Automatic: 2.
	Concurrent int `json:"concurrent"`
}

// BuildLimits are the limits a build runs with. CPUs and MemoryMB are 0
// for no cap.
type BuildLimits BuildSettings

const (
	buildLimitsKey      = "build_limits"
	DefaultBuildMinutes = 30
	DefaultBuilds       = 2
	MaxBuildMinutes     = 240
	MaxBuilds           = 8
	MinBuildMemoryMB    = 256
	// buildCPUShares makes builds give way: when the processor is busy, a
	// service (1024) gets four times as much of it as a build step.
	buildCPUShares = 256
)

func (l BuildLimits) String() string {
	cpu := "all CPU cores (running apps go first)"
	if l.CPUs > 0 {
		cpu = strconv.FormatFloat(l.CPUs, 'f', -1, 64) + " CPU"
	}
	mem := "no memory limit"
	if l.MemoryMB > 0 {
		mem = fmt.Sprintf("%d MB of memory", l.MemoryMB)
	}
	return fmt.Sprintf("%s, %s, %s", cpu, mem, minutes(l.Minutes))
}

func minutes(n int) string {
	if n == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", n)
}

// LoadBuildSettings reads the saved build limits.
func LoadBuildSettings(ctx context.Context, st *store.Store) BuildSettings {
	var b BuildSettings
	if v, _ := st.Setting(ctx, buildLimitsKey); v != "" {
		_ = json.Unmarshal([]byte(v), &b)
	}
	return b
}

// SaveBuildSettings validates and stores the build limits. memTotalMB is
// the server's memory, 0 if unknown.
func SaveBuildSettings(ctx context.Context, st *store.Store, b BuildSettings, memTotalMB int) error {
	cores := runtime.NumCPU()
	switch {
	case math.IsNaN(b.CPUs) || b.CPUs < 0 || (b.CPUs > 0 && b.CPUs < 0.1):
		return fmt.Errorf("give builds at least 0.1 CPU, or 0 for automatic")
	case b.CPUs > float64(cores):
		return fmt.Errorf("this server has %d CPU cores", cores)
	case b.MemoryMB < 0 || (b.MemoryMB > 0 && b.MemoryMB < MinBuildMemoryMB):
		return fmt.Errorf("give builds at least %d MB of memory, or 0 for automatic", MinBuildMemoryMB)
	case memTotalMB > 0 && b.MemoryMB > memTotalMB:
		return fmt.Errorf("this server has %d MB of memory", memTotalMB)
	case b.Minutes < 0 || b.Minutes > MaxBuildMinutes:
		return fmt.Errorf("the time limit must be between 1 and %d minutes, or 0 for automatic", MaxBuildMinutes)
	case b.Concurrent < 0 || b.Concurrent > MaxBuilds:
		return fmt.Errorf("between 1 and %d builds can run at once, or 0 for automatic", MaxBuilds)
	}
	j, _ := json.Marshal(b)
	return st.SetSetting(ctx, buildLimitsKey, string(j))
}

// Effective fills in the automatic values. memoryMB is the automatic memory
// limit, 0 if the server's memory isn't known.
func (b BuildSettings) Effective(memoryMB int) BuildLimits {
	l := BuildLimits(b)
	if l.MemoryMB == 0 {
		l.MemoryMB = memoryMB
	}
	if l.Minutes == 0 {
		l.Minutes = DefaultBuildMinutes
	}
	if l.Concurrent == 0 {
		l.Concurrent = DefaultBuilds
	}
	return l
}

// AutoBuildMemoryMB is a build's automatic memory limit: a build (npm
// install, compilers) is often the hungriest thing a small server runs, so
// it may use what services may use, and at least 512 MB.
func (c Capacity) AutoBuildMemoryMB() int { return max(c.AvailableMB, 512) }

func (m *Manager) buildLimits(ctx context.Context) BuildLimits {
	mem := 0
	if c, ok := m.capacity(); ok {
		mem = c.AutoBuildMemoryMB()
	}
	return LoadBuildSettings(context.WithoutCancel(ctx), m.store).Effective(mem)
}

// buildSlots hands out numbered turns to build. Each number has its own
// network, so builds running at the same time can't reach each other.
type buildSlots struct {
	mu   sync.Mutex
	used map[int]bool
	free chan struct{} // closed when a slot is released
}

// take waits for a slot. limit is read again on every try, so a changed
// setting applies to builds already waiting. waiting is called once if
// there is a queue.
func (s *buildSlots) take(ctx context.Context, limit func() int, waiting func()) (int, error) {
	for {
		n := limit()
		s.mu.Lock()
		if s.used == nil {
			s.used = map[int]bool{}
		}
		if len(s.used) < n {
			i := 0
			for s.used[i] {
				i++
			}
			s.used[i] = true
			s.mu.Unlock()
			return i, nil
		}
		if s.free == nil {
			s.free = make(chan struct{})
		}
		ch := s.free
		s.mu.Unlock()
		if waiting != nil {
			waiting()
			waiting = nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (s *buildSlots) release(i int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.used, i)
	if s.free != nil {
		close(s.free)
		s.free = nil
	}
}
