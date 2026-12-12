package frontier

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/badger/v3"
)

// Badger starts ordinary views after all already-assigned commits finish. A
// selector must not join that wait for every small read while writers fsync.
// Publish a read view after each successful owner update instead. A completed
// mutation is visible before its caller returns; reservation still revalidates
// authoritative current state. This stores no candidate/head cache.
type originReadSnapshot struct {
	version  uint64
	tx       *badger.Txn
	mu       snapshotReadGate // One callback per transaction; waiters can follow a newer view.
	readers  int
	retired  bool
	repeated *repeatedReadCache // protected by this snapshot's one-reader gate
}

type originReadViews struct {
	mu        sync.Mutex
	published atomic.Pointer[originReadSnapshot]
	current   *originReadSnapshot
	changed   chan struct{}
	closing   bool
	active    sync.WaitGroup
}

func (s *Store) refreshOriginReadView() {
	if s.migrationOnly {
		return
	}
	if !s.originCatalogSelected.Load() && !s.evidenceOwnerEnabled.Load() {
		return
	}
	views := &s.originViews
	views.mu.Lock()
	if views.closing {
		views.mu.Unlock()
		return
	}
	views.active.Add(1)
	views.mu.Unlock()
	defer views.active.Done()
	next := s.db.NewTransaction(false)
	views.mu.Lock()
	if views.closing || !s.originCatalogSelected.Load() && !s.evidenceOwnerEnabled.Load() {
		views.mu.Unlock()
		next.Discard()
		return
	}
	previous := views.current
	if previous != nil && previous.tx.ReadTs() >= next.ReadTs() {
		views.mu.Unlock()
		next.Discard()
		return
	}
	views.current = &originReadSnapshot{tx: next, version: next.ReadTs(), mu: newSnapshotReadGate()}
	if views.changed != nil {
		close(views.changed)
	}
	views.changed = make(chan struct{})
	views.published.Store(views.current)
	if previous != nil {
		previous.retired = true
	}
	discard := previous != nil && previous.readers == 0
	views.mu.Unlock()
	if discard {
		previous.tx.Discard()
	}
}

func (s *Store) selectionView(fn func(*badger.Txn) error) error {
	return s.originReadView("publisher_selection_view_wait", fn)
}

// A selectable one-reader lease lets queued reads follow a newly published
// committed transaction without waiting for the old transaction's callback.
type snapshotReadGate chan struct{}

func newSnapshotReadGate() snapshotReadGate {
	g := make(snapshotReadGate, 1)
	g <- struct{}{}
	return g
}
func (g snapshotReadGate) Lock()   { <-g }
func (g snapshotReadGate) Unlock() { g <- struct{}{} }

func (s *Store) releaseOriginSnapshot(current *originReadSnapshot) {
	views := &s.originViews
	views.mu.Lock()
	current.readers--
	discard := current.retired && current.readers == 0
	views.mu.Unlock()
	if discard {
		current.tx.Discard()
	}
}

func (s *Store) originReadView(waitMetric string, fn func(*badger.Txn) error) error {
	wait := time.Now()
	measured := false
	redirects := int64(0)
	defer func() {
		if !measured {
			s.publisherDuration(waitMetric, time.Since(wait))
		}
		if redirects > 0 {
			s.publicationMetric("read_view_redirects", redirects)
		}
	}()
	views := &s.originViews
	views.mu.Lock()
	if views.closing {
		views.mu.Unlock()
		return badger.ErrDBClosed
	}
	views.active.Add(1)
	views.mu.Unlock()
	defer views.active.Done()
	for {
		views.mu.Lock()
		if views.closing {
			views.mu.Unlock()
			return badger.ErrDBClosed
		}
		current, changed := views.current, views.changed
		if current != nil {
			current.readers++
		}
		views.mu.Unlock()
		if current == nil {
			return s.db.View(func(tx *badger.Txn) error {
				s.publisherDuration(waitMetric, time.Since(wait))
				measured = true
				return fn(tx)
			})
		}
		acquired := false
		select {
		case <-current.mu:
			acquired = true
		case <-changed:
		}
		if !acquired {
			s.releaseOriginSnapshot(current)
			redirects++
			continue
		}
		views.mu.Lock()
		latest := views.current == current && !views.closing
		views.mu.Unlock()
		if !latest {
			current.mu.Unlock()
			s.releaseOriginSnapshot(current)
			redirects++
			continue
		}
		return func() error {
			defer s.releaseOriginSnapshot(current)
			defer current.mu.Unlock()
			s.publisherDuration(waitMetric, time.Since(wait))
			measured = true
			return fn(current.tx)
		}()
	}
}

// Retire the native view when restoring legacy selection. Keeping an unused
// old timestamp pinned would prevent reclamation after the downgrade.
func (s *Store) retireOriginReadView() {
	views := &s.originViews
	views.mu.Lock()
	current := views.current
	views.current = nil
	views.published.Store(nil)
	if views.changed != nil {
		close(views.changed)
		views.changed = nil
	}
	if current != nil {
		current.retired = true
	}
	discard := current != nil && current.readers == 0
	views.mu.Unlock()
	if discard {
		current.tx.Discard()
	}
}

func (s *Store) closeOriginReadViews() {
	views := &s.originViews
	views.mu.Lock()
	views.closing = true
	current := views.current
	views.current = nil
	views.published.Store(nil)
	if views.changed != nil {
		close(views.changed)
		views.changed = nil
	}
	if current != nil {
		current.retired = true
	}
	discard := current != nil && current.readers == 0
	views.mu.Unlock()
	if discard {
		current.tx.Discard()
	}
	views.active.Wait()
}

// Only bounded publisher read plans belong here. Historical/UI scans retain
// independent database transactions so they cannot monopolize the selector's
// shared read view. Every mutation still rechecks authoritative current state.
func (s *Store) boundedReadView(fn func(*badger.Txn) error) error {
	if s.originCatalogSelected.Load() || s.evidenceOwnerEnabled.Load() {
		return s.originReadView("publisher_maintenance_view_wait", fn)
	}
	return s.view(fn)
}
