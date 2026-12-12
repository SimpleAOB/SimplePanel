package cleanup

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

func img(id string, size int64, tags ...string) docker.ImageSummary {
	return docker.ImageSummary{ID: id, RepoTags: tags, Size: size, Created: int64(len(id))}
}

func refs(rs []Removal) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Ref+" "+r.Reason)
	}
	slices.Sort(out)
	return out
}

func TestPlanKeepsNewestBuildsPerApp(t *testing.T) {
	in := Inputs{
		Images: []docker.ImageSummary{
			img("a1", 100, "simplepanel/shop_web:1"),
			img("a2", 100, "simplepanel/shop_web:2"),
			img("a3", 100, "simplepanel/shop_web:3"),
			img("a10", 100, "simplepanel/shop_web:10"), // numeric, not string, order
			img("a11", 100, "simplepanel/shop_web:11"),
		},
		AppServices: map[string]bool{"shop_web": true},
		Keep:        2,
	}
	got := refs(Plan(in))
	want := []string{"simplepanel/shop_web:1 old-build", "simplepanel/shop_web:2 old-build", "simplepanel/shop_web:3 old-build"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPlanNeverRemovesWhatIsUsed(t *testing.T) {
	in := Inputs{
		Images: []docker.ImageSummary{
			img("a1", 100, "simplepanel/shop_web:1"), // a stopped container uses it
			img("a2", 100, "simplepanel/shop_web:2"), // the service's rollback spec
			img("a3", 100, "simplepanel/shop_web:3"),
			img("a4", 100, "simplepanel/shop_web:4"),
			img("b1", 100, "simplepanel/gone_api:7"), // deleted app, still running somehow
			img("b2", 100, "simplepanel/gone_api:8"), // deleted app
			img("c1", 100, "simplepanel/busy_app:1"), // app being deployed
			img("c2", 100, "simplepanel/busy_app:2"),
			img("c3", 100, "simplepanel/busy_app:3"),
			img("d1", 100, "postgres:16"),
			img("d2", 100), // untagged: left to the dangling prune
		},
		InUse:        map[string]bool{"a1": true, "simplepanel/gone_api:7": true},
		ServiceRefs:  []string{"simplepanel/shop_web:2"},
		AppServices:  map[string]bool{"shop_web": true, "busy_app": true},
		BusyServices: map[string]bool{"busy_app": true},
		Keep:         1,
	}
	got := refs(Plan(in))
	want := []string{"simplepanel/gone_api:8 deleted-app", "simplepanel/shop_web:3 old-build"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPlanProtectsImagesReferencedByID(t *testing.T) {
	in := Inputs{
		Images: []docker.ImageSummary{
			img("sha256:a1", 100, "simplepanel/shop_web:1"),
			img("sha256:a2", 100, "simplepanel/shop_web:2"), // previous spec, by ID
			img("sha256:a3", 100, "simplepanel/shop_web:3"),
			img("sha256:a4", 100, "simplepanel/shop_web:4"),
			img("sha256:b1", 100, "simplepanel/gone_api:1"), // deleted app, still referenced by ID
		},
		ServiceRefs: []string{"sha256:a4", "sha256:a2", "sha256:b1"},
		AppServices: map[string]bool{"shop_web": true},
		Keep:        1,
	}
	got := refs(Plan(in))
	want := []string{"simplepanel/shop_web:1 old-build", "simplepanel/shop_web:3 old-build"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPlanPanelImages(t *testing.T) {
	in := Inputs{
		Images: []docker.ImageSummary{
			{ID: "p1", Created: 1, RepoTags: []string{"ghcr.io/simpleaob/simplepanel:1.0.0"}},
			{ID: "p2", Created: 2, RepoTags: []string{"ghcr.io/simpleaob/simplepanel:1.1.0"}, RepoDigests: []string{"ghcr.io/simpleaob/simplepanel@sha256:bbb"}},
			{ID: "p3", Created: 3, RepoTags: []string{"ghcr.io/simpleaob/simplepanel:1.2.0"}, RepoDigests: []string{"ghcr.io/simpleaob/simplepanel@sha256:ccc"}},
			{ID: "p4", Created: 4, RepoTags: []string{"ghcr.io/simpleaob/simplepanel:1.3.0"}}, // pulled, update not switched yet
		},
		ServiceRefs: []string{"ghcr.io/simpleaob/simplepanel:1.2.0@sha256:ccc", "ghcr.io/simpleaob/simplepanel:latest@sha256:bbb"},
		PanelRepo:   "ghcr.io/simpleaob/simplepanel",
	}
	got := refs(Plan(in))
	want := []string{"ghcr.io/simpleaob/simplepanel:1.0.0 old-panel"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPlanBytesOnlyWhenAllTagsGo(t *testing.T) {
	in := Inputs{
		Images: []docker.ImageSummary{
			{ID: "x", Size: 500, SharedSize: 100, RepoTags: []string{"simplepanel/a_b:1", "simplepanel/a_b:2"}},
			{ID: "y", Size: 300, RepoTags: []string{"simplepanel/a_b:3", "simplepanel/a_b:4"}},
		},
		AppServices: map[string]bool{"a_b": true},
		Keep:        1,
	}
	var total int64
	for _, r := range Plan(in) {
		total += r.Bytes
	}
	// x loses both tags (400 unique bytes); y keeps :4.
	if total != 400 {
		t.Fatalf("bytes = %d, want 400", total)
	}
}

func TestSplitRef(t *testing.T) {
	for in, want := range map[string][2]string{
		"simplepanel/a:12":             {"simplepanel/a", "12"},
		"localhost:5000/x":             {"localhost:5000/x", ""},
		"localhost:5000/x:1@sha256:ab": {"localhost:5000/x", "1"},
		"nginx":                        {"nginx", ""},
	} {
		r, tag := splitRef(in)
		if r != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q %q", in, r, tag)
		}
	}
}

func TestSettingsValidate(t *testing.T) {
	h := 24
	bad := []Settings{{Hour: &h}, {Keep: 21}, {Keep: -1}, {CacheMB: -2}, {DiskPct: 30}, {DiskPct: 100}}
	for _, s := range bad {
		if s.Validate() == nil {
			t.Errorf("%+v should be refused", s)
		}
	}
	z := 0
	good := []Settings{{}, {Hour: &z, Keep: 5, CacheMB: 2048, DiskPct: 90}, {DiskPct: -1, CacheMB: -1}}
	for _, s := range good {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	if (Settings{}).KeepOr() != 2 || (Settings{}).HourOr() != 4 || (Settings{}).DiskPctOr() != 85 {
		t.Fatal("defaults changed")
	}
}

func TestAutoCache(t *testing.T) {
	const gb = 1 << 30
	for disk, want := range map[int64]int64{10 * gb: 512 << 20, 40 * gb: 2 * gb, 500 * gb: 5 * gb} {
		if got := AutoCacheBytes(disk); got != want {
			t.Errorf("AutoCacheBytes(%d GB) = %d MB, want %d MB", disk/gb, got>>20, want>>20)
		}
	}
}

type fakeDocker struct {
	images    []docker.ImageSummary
	removed   []string
	inUse     map[string]bool
	cacheKeep int64
}

func (f *fakeDocker) Images(context.Context) ([]docker.ImageSummary, error) { return f.images, nil }
func (f *fakeDocker) ImageRemove(_ context.Context, ref string) error {
	if ref == "simplepanel/p_web:1" {
		return &docker.APIError{Status: 409, Message: "image is being used by stopped container"}
	}
	f.removed = append(f.removed, ref)
	return nil
}
func (f *fakeDocker) PruneDanglingImages(context.Context, int) (docker.PruneResult, error) {
	return docker.PruneResult{Deleted: 3, Freed: 1000}, nil
}
func (f *fakeDocker) PruneBuildCache(_ context.Context, keep int64) (docker.PruneResult, error) {
	f.cacheKeep = keep
	return docker.PruneResult{Deleted: 7, Freed: 5000}, nil
}
func (f *fakeDocker) DiskUsage(context.Context) (*docker.DiskUsage, error) {
	return &docker.DiskUsage{Images: f.images}, nil
}
func (f *fakeDocker) ContainerImages(context.Context) (map[string]bool, error) { return f.inUse, nil }
func (f *fakeDocker) ServiceImages(context.Context) ([]string, error)          { return nil, nil }

func TestRun(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p, err := st.CreateProject(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateApp(ctx, &store.App{ProjectID: p.ID, Name: "web", Kind: "app"}); err != nil {
		t.Fatal(err)
	}
	fd := &fakeDocker{images: []docker.ImageSummary{
		img("1", 10, "simplepanel/p_web:1"),
		img("2", 10, "simplepanel/p_web:2"),
		img("3", 10, "simplepanel/p_web:3"),
		img("4", 10, "simplepanel/p_web:4"),
		img("9", 10, "simplepanel/old_app:9"),
	}}
	s := New(Config{}, st, fd, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := s.SaveSettings(ctx, Settings{CacheMB: 300}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Run(ctx, "manual")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(fd.removed)
	if want := []string{"simplepanel/old_app:9", "simplepanel/p_web:2"}; !slices.Equal(fd.removed, want) {
		t.Fatalf("removed %v, want %v", fd.removed, want)
	}
	if res.Images != 2 || res.Skipped != 1 || res.Dangling != 3 || res.Cache != 7 || res.Freed != 20+1000+5000 {
		t.Fatalf("result %+v", res)
	}
	if fd.cacheKeep != 300<<20 {
		t.Fatalf("cache kept %d", fd.cacheKeep)
	}
	if last := s.Last(ctx); last == nil || last.Images != 2 || last.Trigger != "manual" {
		t.Fatalf("last %+v", last)
	}
	// A deploy in progress leaves the app's images alone.
	d, err := st.CreateDeployment(ctx, 1, "manual")
	if err != nil || d == nil {
		t.Fatal(err)
	}
	fd.removed = nil
	fd.images = append(fd.images, img("0", 10, "simplepanel/p_web:0"))
	if _, err := s.Run(ctx, "manual"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(fd.removed, "simplepanel/p_web:0") {
		t.Fatalf("removed an image of an app being deployed: %v", fd.removed)
	}
}

func TestDue(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(Config{}, st, &fakeDocker{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	at := func(h int) {
		s.now = func() time.Time { return time.Date(2026, 12, 8, h, 10, 0, 0, time.Local) }
	}
	at(3)
	if s.due(ctx) != "" {
		t.Fatal("ran outside its hour")
	}
	at(4)
	if s.due(ctx) != "schedule" {
		t.Fatal("did not run at 04:00")
	}
	if _, err := s.Run(ctx, "schedule"); err != nil {
		t.Fatal(err)
	}
	if s.due(ctx) != "" {
		t.Fatal("ran twice in one day")
	}
	if err := s.SaveSettings(ctx, Settings{Off: true}); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 12, 9, 4, 10, 0, 0, time.Local) }
	if s.due(ctx) != "" {
		t.Fatal("ran while turned off")
	}
}
