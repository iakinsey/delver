package frontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Reclamation controls physical obsolete-version cleanup, independently of
// logical retention. A budget is checked between atomic Badger file rewrites.
type Reclamation struct {
	Interval Lifetime `json:"interval"`
	Budget   Lifetime `json:"budget"`
	MaxFiles int      `json:"max_files"`
}

func DefaultReclamation() Reclamation {
	return Reclamation{Lifetime(30 * time.Second), Lifetime(2 * time.Second), 32}
}
func (r *Reclamation) Resolve() error {
	if *r == (Reclamation{}) {
		*r = DefaultReclamation()
	}
	if r.Interval < Lifetime(100*time.Millisecond) || r.Interval > Lifetime(time.Hour) || r.Budget < Lifetime(time.Millisecond) || r.Budget > Lifetime(30*time.Second) || r.MaxFiles < 1 || r.MaxFiles > 128 {
		return fmt.Errorf("reclamation interval must be 100ms–1h, budget 1ms–30s, files 1–128")
	}
	return nil
}

type ReclamationStats struct {
	Passes         int64     `json:"passes"`
	Files          int64     `json:"files"`
	ReclaimedBytes int64     `json:"reclaimed_bytes"`
	DurationNS     int64     `json:"duration_ns"`
	BeforeBytes    int64     `json:"before_bytes"`
	AfterBytes     int64     `json:"after_bytes"`
	LastError      string    `json:"error,omitempty"`
	Running        bool      `json:"running"`
	Next           time.Time `json:"next"`
}

func physicalBytes(path string) (int64, error) {
	entries, e := os.ReadDir(path)
	if e != nil {
		return 0, e
	}
	var n int64
	for _, p := range entries {
		if p.IsDir() {
			continue
		}
		info, e := os.Stat(filepath.Join(path, p.Name()))
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return 0, e
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			n += stat.Blocks * 512
		} else {
			return 0, fmt.Errorf("allocated block accounting unavailable")
		}
	}
	return n, nil
}
func (s *Store) ReclamationStats() ReclamationStats {
	s.gcStateMu.Lock()
	defer s.gcStateMu.Unlock()
	return s.gcState
}
func (s *Store) MaintenanceInterval() time.Duration {
	return min(time.Duration(s.params.Retention.CleanupInterval), time.Duration(s.params.Reclamation.Interval))
}
func (s *Store) Maintain(ctx context.Context, now time.Time) error {
	if !s.maintenanceMu.TryLock() {
		return nil
	}
	defer s.maintenanceMu.Unlock()
	if s.closed.Load() {
		return badger.ErrDBClosed
	}
	if !now.Before(s.nextRetention) {
		if _, e := s.Cleanup(ctx, now); e != nil {
			return e
		}
		s.nextRetention = now.Add(time.Duration(s.params.Retention.CleanupInterval))
	}
	state := s.ReclamationStats()
	if !now.Before(state.Next) {
		if err := s.Reclaim(ctx); err != nil {
			return err
		}
		return s.rebuildSchedulingSpans(ctx)
	}
	return nil
}
func (s *Store) Reclaim(ctx context.Context) (err error) {
	if !s.gcMu.TryLock() {
		return nil
	}
	defer s.gcMu.Unlock()
	if s.closed.Load() {
		return badger.ErrDBClosed
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	before, e := physicalBytes(s.params.Path)
	if e != nil {
		return e
	}
	start := time.Now()
	var files int64
	s.gcStateMu.Lock()
	s.gcState.Running = true
	s.gcStateMu.Unlock()
	defer func() {
		after, e := physicalBytes(s.params.Path)
		if err == nil && e != nil {
			err = e
		}
		s.gcStateMu.Lock()
		s.gcState.Passes++
		s.gcState.Files += files
		s.gcState.DurationNS += time.Since(start).Nanoseconds()
		s.gcState.BeforeBytes = before
		s.gcState.AfterBytes = after
		if after < before {
			s.gcState.ReclaimedBytes += before - after
		}
		s.gcState.Running = false
		s.gcState.Next = time.Now().Add(time.Duration(s.params.Reclamation.Interval))
		s.gcState.LastError = ""
		if err != nil {
			s.gcState.LastError = err.Error()
		}
		s.gcStateMu.Unlock()
	}()
	for files < int64(s.params.Reclamation.MaxFiles) && time.Since(start) < time.Duration(s.params.Reclamation.Budget) {
		if err = ctx.Err(); err != nil {
			return err
		}
		// Badger needs room to copy the live portion of one file. Keep the existing
		// admission reserve untouched; no manual file deletion or sync relaxation.
		var reserveErr error
		if reserveErr = s.checkGCHeadroom(); reserveErr != nil {
			return reserveErr
		}
		e = s.db.RunValueLogGC(.5)
		if errors.Is(e, badger.ErrNoRewrite) {
			return nil
		}
		if e != nil {
			return e
		}
		files++
	}
	return nil
}
func (s *Store) checkGCHeadroom() error { return gcHeadroom(s.params.Path) }

// familyKey restricts the versioned codec to mutable large family evidence.
func familyKey(key string) bool {
	return strings.HasPrefix(key, "trap/family/") || strings.HasPrefix(key, "repeated/family/")
}
func (s *Store) Path() string { return s.params.Path }
