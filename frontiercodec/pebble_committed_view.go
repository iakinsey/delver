package frontiercodec

import (
	"github.com/cockroachdb/pebble/v2"
	"sync"
)

type pebbleCommittedSnapshot struct {
	snapshot *pebble.Snapshot
	users    int
	retired  bool
}
type pebbleCommittedViews struct {
	sync.Mutex
	current *pebbleCommittedSnapshot
	closed  bool
	active  sync.WaitGroup
}

// Pebble's visible sequence advances before the synchronous WAL wait completes.
// Publish a separate snapshot only AFTER Sync returns, while this engine's
// writer ownership is held. Readers never borrow unconfirmed identity writes.
func (s *Pebble) publishReadView() {
	next := s.db.NewSnapshot()
	s.views.Lock()
	old := s.views.current
	s.views.current = &pebbleCommittedSnapshot{snapshot: next}
	if old != nil {
		old.retired = true
	}
	discard := old != nil && old.users == 0
	s.views.Unlock()
	if discard {
		_ = old.snapshot.Close()
	}
}

func (s *Pebble) closeReadViews() {
	s.views.Lock()
	s.views.closed = true
	old := s.views.current
	s.views.current = nil
	if old != nil {
		old.retired = true
	}
	discard := old != nil && old.users == 0
	s.views.Unlock()
	if discard {
		_ = old.snapshot.Close()
	}
	s.views.active.Wait()
}
