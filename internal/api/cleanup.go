package api

import (
	"context"
	"net/http"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/cleanup"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// UseCleanup attaches automatic disk cleanup.
func (s *Server) UseCleanup(c *cleanup.Service) *Server {
	s.cleanup = c
	return s
}

func (s *Server) cleanupState(ctx context.Context) map[string]any {
	set := s.cleanup.Settings(ctx)
	total, used := s.cleanup.Disk()
	zone, _ := time.Now().Zone()
	var next int64
	if t := s.cleanup.NextRun(ctx); !t.IsZero() {
		next = t.Unix()
	}
	return map[string]any{
		"settings": set,
		"effective": map[string]any{
			"hour": set.HourOr(), "keep": set.KeepOr(), "diskPct": set.DiskPctOr(),
			"autoCacheBytes": cleanup.AutoCacheBytes(total),
		},
		"last":      s.cleanup.Last(ctx),
		"running":   s.cleanup.Running(),
		"diskTotal": total,
		"diskUsed":  used,
		"timeZone":  zone,
		"nextRun":   next,
	}
}

// getCleanup reports settings, the last run and, with ?estimate=1, what a
// run would free now (that asks Docker, which takes a moment).
func (s *Server) getCleanup(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	if s.cleanup == nil {
		writeErr(w, 503, "disk cleanup is not available")
		return
	}
	out := s.cleanupState(r.Context())
	if r.URL.Query().Get("estimate") == "1" {
		e, err := s.cleanup.Estimate(r.Context())
		if err != nil {
			out["estimateError"] = err.Error()
		} else {
			out["estimate"] = e
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) putCleanupSettings(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	if s.cleanup == nil {
		writeErr(w, 503, "disk cleanup is not available")
		return
	}
	var in cleanup.Settings
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.cleanup.SaveSettings(r.Context(), in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, s.cleanupState(r.Context()))
}

// runCleanup starts a run in the background; the UI polls getCleanup.
func (s *Server) runCleanup(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdminScope(w, u, store.ScopeManage) {
		return
	}
	if s.cleanup == nil {
		writeErr(w, 503, "disk cleanup is not available")
		return
	}
	if err := s.cleanup.RunAsync(r.Context(), "manual"); err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	writeJSON(w, 202, s.cleanupState(r.Context()))
}
