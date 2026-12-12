package frontier

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/dgraph-io/badger/v3"
)

// RestoreNativeProjectionRevision rebases the legacy outbox above both its
// retired cursor and the receiving ledger's native revision. The operation
// keeps workers paused until the receiver has accepted this same watermark.
func (s *MigrationSource) RestoreNativeProjectionRevision(ctx context.Context, job string, minimum int64) (int64, error) {
	if job == "" || len(job) > 256 || minimum < 0 || minimum == math.MaxInt64 || s.store.policy == nil {
		return 0, errors.New("stable restore identity, available revision and current protection required")
	}
	store := s.store
	fence := store.policy.WriteFence()
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := fence(); err != nil {
		return 0, err
	}
	if err := store.checkDisk(); err != nil {
		return 0, err
	}
	var revision int64
	err := store.update(func(tx *badger.Txn) error {
		key := fmt.Sprintf("%sprojection-revision", nativeRestorePrefix(job))
		if err := read(tx, key, &revision); err == nil {
			if revision < minimum {
				return errors.New("projection restore revision changed during replay")
			}
			return fence()
		} else if !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte("repeated/projection/")
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		it.Seek(opts.Prefix)
		pending := it.ValidForPrefix(opts.Prefix)
		it.Close()
		if pending {
			return errors.New("retired projection must be reconciled before writer handoff")
		}
		if err := repeatedRead(tx, "repeated/revision", &revision); err != nil {
			return err
		}
		revision = max(revision, minimum)
		if revision < 0 || revision == math.MaxInt64 {
			return errors.New("legacy projection revision exhausted")
		}
		if err := write(tx, "repeated/revision", revision); err != nil {
			return err
		}
		// The paused operation has drained native reports and removed the
		// retired outbox. Do not make resume scan a revision-sized empty gap.
		if err := write(tx, "repeated/projected", revision); err != nil {
			return err
		}
		if err := write(tx, key, revision); err != nil {
			return err
		}
		return fence()
	})
	return revision, err
}
