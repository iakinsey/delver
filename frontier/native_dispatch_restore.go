package frontier

import (
	"context"
	"errors"

	"github.com/dgraph-io/badger/v3"
)

// RestoreNativeDispatchCount preserves consumed request capacity after native
// activation. Restoring an old snapshot would discard this work; the paused
// reverse-projection operation instead writes the current authoritative total.
func (s *MigrationSource) RestoreNativeDispatchCount(ctx context.Context, job string, count int64) error {
	if job == "" || len(job) > 256 || count < 0 {
		return errors.New("stable native dispatch restoration required")
	}
	store := s.store
	fence := store.policy.WriteFence()
	store.mu.Lock()
	defer store.mu.Unlock()
	if e := ctx.Err(); e != nil {
		return e
	}
	return store.update(func(tx *badger.Txn) error {
		key := nativeRestorePrefix(job) + "dispatches"
		var previous int64
		if e := read(tx, key, &previous); e == nil {
			if previous != count {
				return errors.New("native dispatch restoration replay changed checkpoint")
			}
			return fence()
		} else if !errors.Is(e, badger.ErrKeyNotFound) {
			return e
		}
		if e := read(tx, "meta/dispatched", &previous); e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
			return e
		}
		if count < previous {
			return errors.New("native dispatch restoration would refund consumed capacity")
		}
		if e := write(tx, "meta/dispatched", count); e != nil {
			return e
		}
		if e := write(tx, key, count); e != nil {
			return e
		}
		return fence()
	})
}
