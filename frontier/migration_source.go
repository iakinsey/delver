package frontier

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// MigrationSource owns the old database solely for bounded handoff and cleanup.
// It deliberately does not implement the active frontier/queue interfaces.
// The old selector and its index reconstruction are never started.
type MigrationSource struct{ store *Store }

// ReconcileOutcome settles metadata already durably handed to a downstream
// queue before migration. It does not acknowledge that queue or replace its
// analysis/output processing. The ordinary generation, retry and terminal
// transitions remain authoritative, and replay cannot complete a newer request.
func (s *MigrationSource) ReconcileOutcome(ctx context.Context, r message.FetcherResponse) error {
	uri, err := Normalize(r.URI, "")
	if err != nil {
		return err
	}
	err = s.store.policy.GuardMany([]string{uri}, func() error {
		s.store.mu.Lock()
		defer s.store.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.store.update(func(tx *badger.Txn) error {
			var c Candidate
			if err := s.store.readCandidate(tx, uri, &c); err == badger.ErrKeyNotFound {
				return nil
			} else if err != nil {
				return err
			}
			if c.Request.FrontierGeneration != r.FrontierGeneration {
				return nil
			}
			return s.store.outcomeTx(tx, uri, r, nil)
		})
	})
	if errors.Is(err, protection.ErrBlocked) {
		return nil
	}
	return err
}

func OpenMigrationSource(params StoreParams) (*MigrationSource, error) {
	if _, err := os.Stat(filepath.Join(params.Path, "MANIFEST")); err != nil {
		return nil, err
	}
	store, err := openStore(params, false)
	if err != nil {
		return nil, err
	}
	return &MigrationSource{store: store}, nil
}

// OpenMigrationDestination permits a fresh legacy destination for reverse
// projection of a crawl created natively. It never starts the legacy selector
// or rebuilds scheduling indexes. Source capture remains strict about absence.
func OpenMigrationDestination(params StoreParams) (*MigrationSource, error) {
	store, err := openStore(params, false)
	if err != nil {
		return nil, err
	}
	return &MigrationSource{store: store}, nil
}
func (s *MigrationSource) Close() error                       { return s.store.Close() }
func (s *MigrationSource) SetProtection(p *protection.Policy) { s.store.SetProtection(p) }
func (s *MigrationSource) PurgeMatching(ctx context.Context, match func(string) bool) error {
	return s.store.PurgeMatching(ctx, match)
}
func (s *MigrationSource) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	return s.store.VerifyNoMatches(ctx, match)
}
func (s *MigrationSource) ReadPrimaryMigrationPage(ctx context.Context, cursor string, limit int) (PrimaryMigrationPage, error) {
	return s.store.ReadPrimaryMigrationPage(ctx, cursor, limit)
}
func (s *MigrationSource) ReadStagedMigrationPage(ctx context.Context, cursor string, limit int) (StagedMigrationPage, error) {
	return s.store.ReadStagedMigrationPage(ctx, cursor, limit)
}

// ReadDetectorMigrationPage exports supported, policy-checked detector state.
// A nil Value explicitly invalidates derived state whose support was purged.
// The source and supplied policy predicate must remain immutable across pages.
func (s *MigrationSource) ReadDetectorMigrationPage(ctx context.Context, cursor string, limit int, match func(string) bool, visit func(ReplayDetectorRecord) error) (ReplayDetectorPage, error) {
	return s.store.replayDetectorRecords(ctx, cursor, limit, match, visit, true)
}
func (s *MigrationSource) AckStagedMigrationPage(ctx context.Context, page StagedMigrationPage) error {
	return s.store.AckStagedMigrationPage(ctx, page)
}

// ReplayStagedCohort uses the retained database's owner without rebuilding
// scheduling indexes or activating workers. Export never acknowledges source
// records. The caller must keep the source settled and pin the current policy.
func (s *MigrationSource) ReplayStagedCohort(ctx context.Context, out io.Writer, after string, maxChunks int, match func(string) bool) (ReplayStagedCohort, error) {
	return s.store.ReplayStagedCohort(ctx, out, after, maxChunks, match)
}
func (s *MigrationSource) Counts() (map[string]int64, error) {
	counts, err := s.store.Counts()
	if err != nil {
		return nil, err
	}
	return map[string]int64{"deferred_discoveries": counts["deferred_discoveries"], "trap_parked": counts["trap_parked"]}, nil
}
func (s *MigrationSource) FrontierResource() {}

// Restoration changes the retired source's exclusion, not its scheduling
// indexes. Pending primary records are already owned by the native frontier;
// parked discoveries rejoin the ordinary bounded handoff below.
func (s *MigrationSource) RestoreTrap(ctx context.Context, raw string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	blocked := false
	if err := s.store.view(func(tx *badger.Txn) error {
		blocked = s.store.trapBlocked(tx, raw)
		return nil
	}); err != nil || !blocked {
		return err
	}
	return s.store.RestoreTrap(ctx, raw)
}

func (s *MigrationSource) DrainRestoredDiscoveries(ctx context.Context, limit int) error {
	if limit < 1 || limit > 128 {
		return errors.New("restored discovery pass requires 1–128 records")
	}
	return s.store.policy.GuardMany(nil, func() error {
		return s.store.drainParkedDiscoveries(ctx, limit)
	})
}

func (s *MigrationSource) DeferredCount(ctx context.Context) (count int64, err error) {
	err = s.store.view(func(tx *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := read(tx, "meta/staged", &count)
		if err == badger.ErrKeyNotFound {
			return nil
		}
		return err
	})
	return count, err
}

// ReclaimObsolete keeps physical cleanup active while this database is a
// migration source. It deliberately avoids Maintain, which rebuilds the retired
// selector's scheduling spans. Reclaim retains its existing cadence, work budget
// and single-pass ownership checks.
func (s *MigrationSource) ReclaimObsolete(ctx context.Context, now time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if now.Before(s.store.ReclamationStats().Next) {
		return false, nil
	}
	return true, s.store.Reclaim(ctx)
}
func (s *MigrationSource) ReclamationStats() ReclamationStats { return s.store.ReclamationStats() }

// Explicit maintenance retains the ordinary Store's bounded, synchronous GC
// pass without reopening the retired scheduling indexes.
func (s *MigrationSource) Reclaim(ctx context.Context) error { return s.store.Reclaim(ctx) }

// DispatchCount is an administrative checkpoint. Do not mix it into backlog
// runtime Counts: the native resource already owns that cumulative run total.
func (s *MigrationSource) DispatchCount() (int64, error) {
	counts, err := s.store.Counts()
	if err != nil {
		return 0, err
	}
	return counts["dispatched"], nil
}
