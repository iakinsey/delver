package frontier

import (
	"context"
	"fmt"

	"github.com/dgraph-io/badger/v3"
)

// EmptyForOriginInitialization is only a constant-size construction check.
// Existing histories require the explicit, resumable owner migration instead.
func (s *Store) EmptyForOriginInitialization(ctx context.Context) (empty bool, err error) {
	if err = ctx.Err(); err != nil {
		return false, err
	}
	err = s.view(func(tx *badger.Txn) error {
		state, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		if state.Version != 0 {
			return nil
		}
		for _, key := range []string{"meta/sequence", "meta/pending", "meta/reserved", "meta/dispatched"} {
			var n int64
			if err := read(tx, key, &n); err != nil && err != badger.ErrKeyNotFound {
				return err
			}
			if n < 0 {
				return fmt.Errorf("invalid frontier initialization counters")
			}
			if n != 0 {
				return nil
			}
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix, opts.AllVersions, opts.PrefetchValues = []byte("u/"), true, false
		it := tx.NewIterator(opts)
		defer it.Close()
		it.Seek(opts.Prefix)
		empty = !it.ValidForPrefix(opts.Prefix)
		return nil
	})
	return empty, err
}
