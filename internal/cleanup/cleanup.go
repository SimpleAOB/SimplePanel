package cleanup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

const settingKey = "disk_cleanup"
const lastKey = "disk_cleanup_last"

// Settings control automatic cleanup. The zero value of each field means
// its default, so an install that never saved settings gets them.
type Settings struct {
	Off     bool `json:"off"`     // no automatic runs ("Clean up now" still works)
	Hour    *int `json:"hour"`    // local hour of the daily run; default 4
	Keep    int  `json:"keep"`    // build images kept per app; 0 = 2
	CacheMB int  `json:"cacheMb"` // build cache kept; 0 = automatic, -1 = none
	DiskPct int  `json:"diskPct"` // run early above this disk use; 0 = 85, -1 = never
}

const (
	DefaultHour    = 4
	DefaultKeep    = 2
	DefaultDiskPct = 85
	maxKeep        = 20
)

func (s Settings) HourOr() int {
	if s.Hour == nil {
		return DefaultHour
	}
	return *s.Hour
}
func (s Settings) KeepOr() int {
	if s.Keep <= 0 {
		return DefaultKeep
	}
	return s.Keep
}
func (s Settings) DiskPctOr() int {
	if s.DiskPct == 0 {
		return DefaultDiskPct
	}
	return s.DiskPct
}

// Validate checks settings coming from the API.
func (s Settings) Validate() error {
	if h := s.HourOr(); h < 0 || h > 23 {
		return errors.New("hour must be 0 to 23")
	}
	if s.Keep < 0 || s.Keep > maxKeep {
		return fmt.Errorf("keep 1 to %d images per app", maxKeep)
	}
	if s.CacheMB < -1 || s.CacheMB > 1<<20 {
		return errors.New("build cache size must be 0 (automatic), -1 (none) or a size in MB")
	}
	if s.DiskPct != -1 && (s.DiskPct < 0 || s.DiskPct > 99 || (s.DiskPct > 0 && s.DiskPct < 50)) {
		return errors.New("disk level must be 50 to 99 %, or -1 to turn it off")
	}
	return nil
}

// AutoCacheBytes is the build cache kept by default: 5% of the disk,
// between 512 MB and 5 GB. Small servers keep little; the next build only
// downloads and compiles a bit more.
func AutoCacheBytes(diskTotal int64) int64 {
	const mb = 1 << 20
	if diskTotal <= 0 {
		return 1024 * mb
	}
	return min(max(diskTotal/20, 512*mb), 5*1024*mb)
}

// Result describes one cleanup run.
type Result struct {
	At         int64    `json:"at"`
	Trigger    string   `json:"trigger"` // schedule, disk, manual
	DurationMs int64    `json:"durationMs"`
	Images     int      `json:"images"`     // image references removed
	Dangling   int      `json:"dangling"`   // untagged images removed
	Cache      int      `json:"cache"`      // build cache entries removed
	Freed      int64    `json:"freed"`      // bytes, as reported by Docker
	CacheFreed int64    `json:"cacheFreed"` // part of Freed from build cache
	Skipped    int      `json:"skipped"`    // images Docker kept because a container still uses them
	Errors     []string `json:"errors,omitempty"`
}

// Docker is the part of the Docker client cleanup uses.
type Docker interface {
	Images(ctx context.Context) ([]docker.ImageSummary, error)
	ImageRemove(ctx context.Context, ref string) error
	PruneDanglingImages(ctx context.Context, olderThanHours int) (docker.PruneResult, error)
	PruneBuildCache(ctx context.Context, keepBytes int64) (docker.PruneResult, error)
	DiskUsage(ctx context.Context) (*docker.DiskUsage, error)
	ContainerImages(ctx context.Context) (map[string]bool, error)
	ServiceImages(ctx context.Context) ([]string, error)
}

// Config locates things cleanup needs to know about.
type Config struct {
	PanelRepo string // the panel's own image repository
	DiskPath  string // a path on the disk Docker uses
}

type Service struct {
	cfg    Config
	store  *store.Store
	docker Docker
	log    *slog.Logger

	run     sync.Mutex
	mu      sync.Mutex
	running string // trigger of the run in progress
	now     func() time.Time
}

func New(cfg Config, st *store.Store, dc Docker, log *slog.Logger) *Service {
	return &Service{cfg: cfg, store: st, docker: dc, log: log, now: time.Now}
}

func (s *Service) Settings(ctx context.Context) Settings {
	var set Settings
	if v, _ := s.store.Setting(ctx, settingKey); v != "" {
		_ = json.Unmarshal([]byte(v), &set)
	}
	return set
}

func (s *Service) SaveSettings(ctx context.Context, set Settings) error {
	if err := set.Validate(); err != nil {
		return err
	}
	b, _ := json.Marshal(set)
	return s.store.SetSetting(ctx, settingKey, string(b))
}

// Last is the most recent run, nil before the first.
func (s *Service) Last(ctx context.Context) *Result {
	v, _ := s.store.Setting(ctx, lastKey)
	if v == "" {
		return nil
	}
	var r Result
	if json.Unmarshal([]byte(v), &r) != nil {
		return nil
	}
	return &r
}

// Running returns the trigger of the run in progress, or "".
func (s *Service) Running() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Disk returns the size and use of the disk Docker is on.
func (s *Service) Disk() (total, used int64) {
	var fs syscall.Statfs_t
	if s.cfg.DiskPath == "" || syscall.Statfs(s.cfg.DiskPath, &fs) != nil {
		return 0, 0
	}
	total = int64(fs.Blocks) * int64(fs.Bsize)
	return total, total - int64(fs.Bavail)*int64(fs.Bsize)
}

func (s *Service) cacheKeep(set Settings) int64 {
	switch {
	case set.CacheMB < 0:
		return 0
	case set.CacheMB > 0:
		return int64(set.CacheMB) << 20
	}
	total, _ := s.Disk()
	return AutoCacheBytes(total)
}

// inputs gathers what a plan needs. Any error aborts: deleting on partial
// knowledge could remove something in use.
func (s *Service) inputs(ctx context.Context, set Settings, images []docker.ImageSummary) (Inputs, error) {
	in := Inputs{Images: images, Keep: set.KeepOr(), PanelRepo: s.cfg.PanelRepo, AppServices: map[string]bool{}, BusyServices: map[string]bool{}}
	var err error
	if in.InUse, err = s.docker.ContainerImages(ctx); err != nil {
		return in, err
	}
	if in.ServiceRefs, err = s.docker.ServiceImages(ctx); err != nil {
		return in, err
	}
	apps, err := s.store.Apps(ctx, 0)
	if err != nil {
		return in, err
	}
	for i := range apps {
		in.AppServices[apps[i].ServiceName()] = true
	}
	busy, err := s.store.BusyAppServices(ctx)
	if err != nil {
		return in, err
	}
	for _, b := range busy {
		in.BusyServices[b] = true
	}
	return in, nil
}

// Estimate is what a run would free now, and how Docker's space is used.
type Estimate struct {
	ImagesBytes   int64     `json:"imagesBytes"`   // all images
	CacheBytes    int64     `json:"cacheBytes"`    // all build cache
	OldImages     int       `json:"oldImages"`     // image references a run removes
	OldBytes      int64     `json:"oldBytes"`      // their size
	DanglingBytes int64     `json:"danglingBytes"` // untagged images not in use
	CacheFree     int64     `json:"cacheFree"`     // build cache over the limit
	CacheKeep     int64     `json:"cacheKeep"`     // the limit
	Total         int64     `json:"total"`         // all of the above that a run frees
	Removals      []Removal `json:"removals"`
}

func (s *Service) Estimate(ctx context.Context) (*Estimate, error) {
	set := s.Settings(ctx)
	du, err := s.docker.DiskUsage(ctx)
	if err != nil {
		return nil, err
	}
	in, err := s.inputs(ctx, set, du.Images)
	if err != nil {
		return nil, err
	}
	e := &Estimate{ImagesBytes: du.LayersSize, CacheKeep: s.cacheKeep(set), Removals: Plan(in)}
	removed := map[string]bool{}
	for _, r := range e.Removals {
		e.OldBytes += r.Bytes
		removed[r.Ref] = true
	}
	e.OldImages = len(e.Removals)
	e.DanglingBytes = DanglingBytes(du.Images, in.InUse)
	var unused int64
	for _, c := range du.BuildCache {
		e.CacheBytes += c.Size
		if !c.InUse && !c.Shared {
			unused += c.Size
		}
	}
	e.CacheFree = min(max(e.CacheBytes-e.CacheKeep, 0), unused)
	e.Total = e.OldBytes + e.DanglingBytes + e.CacheFree
	return e, nil
}

// ErrBusy is returned when a run is already in progress.
var ErrBusy = errors.New("a cleanup is already running")

// Run cleans up now. trigger says why: schedule, disk or manual.
func (s *Service) Run(ctx context.Context, trigger string) (*Result, error) {
	if !s.begin(trigger) {
		return nil, ErrBusy
	}
	defer s.end()
	return s.do(ctx, trigger)
}

// RunAsync starts a run in the background and returns once it has begun.
func (s *Service) RunAsync(ctx context.Context, trigger string) error {
	if !s.begin(trigger) {
		return ErrBusy
	}
	go func() {
		defer s.end()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
		defer cancel()
		if _, err := s.do(ctx, trigger); err != nil {
			s.log.Warn("disk cleanup failed", "err", err)
			b, _ := json.Marshal(Result{At: s.now().Unix(), Trigger: trigger, Errors: []string{err.Error()}})
			_ = s.store.SetSetting(context.WithoutCancel(ctx), lastKey, string(b))
		}
	}()
	return nil
}

func (s *Service) begin(trigger string) bool {
	if !s.run.TryLock() {
		return false
	}
	s.mu.Lock()
	s.running = trigger
	s.mu.Unlock()
	return true
}

func (s *Service) end() {
	s.mu.Lock()
	s.running = ""
	s.mu.Unlock()
	s.run.Unlock()
}

func (s *Service) do(ctx context.Context, trigger string) (*Result, error) {
	start := s.now()
	set := s.Settings(ctx)
	res := &Result{At: start.Unix(), Trigger: trigger}
	images, err := s.docker.Images(ctx)
	if err != nil {
		return nil, err
	}
	in, err := s.inputs(ctx, set, images)
	if err != nil {
		return nil, err
	}
	for _, r := range Plan(in) {
		err := s.docker.ImageRemove(ctx, r.Ref)
		var ae *docker.APIError
		switch {
		case err == nil:
			res.Images++
			res.Freed += r.Bytes
		case errors.Is(err, docker.ErrNotFound):
		case errors.As(err, &ae) && ae.Status == 409:
			res.Skipped++ // a stopped container (kept for its logs) still uses it
		default:
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", r.Ref, err))
		}
	}
	if p, err := s.docker.PruneDanglingImages(ctx, 1); err != nil {
		res.Errors = append(res.Errors, "untagged images: "+err.Error())
	} else {
		res.Dangling, res.Freed = p.Deleted, res.Freed+p.Freed
	}
	if p, err := s.docker.PruneBuildCache(ctx, s.cacheKeep(set)); err != nil {
		res.Errors = append(res.Errors, "build cache: "+err.Error())
	} else {
		res.Cache, res.CacheFreed, res.Freed = p.Deleted, p.Freed, res.Freed+p.Freed
	}
	res.DurationMs = s.now().Sub(start).Milliseconds()
	b, _ := json.Marshal(res)
	if err := s.store.SetSetting(context.WithoutCancel(ctx), lastKey, string(b)); err != nil {
		s.log.Warn("could not save cleanup result", "err", err)
	}
	s.log.Info("disk cleanup", "trigger", trigger, "images", res.Images, "dangling", res.Dangling,
		"cache", res.Cache, "freedMB", res.Freed>>20, "skipped", res.Skipped, "errors", len(res.Errors))
	return res, nil
}

// NextRun is when the next daily run starts (zero when turned off).
func (s *Service) NextRun(ctx context.Context) time.Time {
	set := s.Settings(ctx)
	if set.Off {
		return time.Time{}
	}
	now := s.now()
	next := time.Date(now.Year(), now.Month(), now.Day(), set.HourOr(), 0, 0, 0, now.Location())
	last := s.Last(ctx)
	ranToday := last != nil && now.Sub(time.Unix(last.At, 0)) < 20*time.Hour && now.Hour() >= set.HourOr()
	if next.Before(now) && (now.Hour() != set.HourOr() || ranToday) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// due reports whether an automatic run should start now, and why.
func (s *Service) due(ctx context.Context) string {
	set := s.Settings(ctx)
	if set.Off {
		return ""
	}
	now := s.now()
	var since time.Duration = 1 << 62
	if last := s.Last(ctx); last != nil {
		since = now.Sub(time.Unix(last.At, 0))
	}
	if now.Hour() == set.HourOr() && since > 20*time.Hour {
		return "schedule"
	}
	if pct := set.DiskPctOr(); pct > 0 && since > 6*time.Hour {
		if total, used := s.Disk(); total > 0 && used*100 >= int64(pct)*total {
			return "disk"
		}
	}
	return ""
}

// Start checks every few minutes whether a run is due.
func (s *Service) Start(ctx context.Context) {
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if trigger := s.due(ctx); trigger != "" {
				if _, err := s.Run(ctx, trigger); err != nil && !errors.Is(err, ErrBusy) {
					s.log.Warn("disk cleanup failed", "err", err)
				}
			}
		}
	}()
}
