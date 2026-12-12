package frontier

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/dgraph-io/badger/v3"
)

// ResetNativeScheduledRevisits removes the retired source's stale schedule
// before replaying authoritative native obligations. Native state remains
// untouched. The paused workspace operation advances the returned cursor only
// after this synchronous deletion; deleted seek cursors remain valid on replay.
func (s *MigrationSource) ResetNativeScheduledRevisits(ctx context.Context, after string, limit int) (next string, scanned int, done bool, err error) {
	return s.resetNativeRetiredPrefix(ctx, "revisit/", after, limit)
}

// Native reports have replaced the retired detector projection. Remove the
// obsolete outbox in bounded pages before transferring writer ownership.
func (s *MigrationSource) ResetNativeLegacyProjection(ctx context.Context, after string, limit int) (next string, scanned int, done bool, err error) {
	return s.resetNativeRetiredPrefix(ctx, "repeated/projection/", after, limit)
}

func (s *MigrationSource) resetNativeRetiredPrefix(ctx context.Context, prefix, after string, limit int) (next string, scanned int, done bool, err error) {
	if limit < 1 || limit > 128 {
		return after, 0, false, errors.New("future reset limit must be 1–128")
	}
	if err = ctx.Err(); err != nil {
		return after, 0, false, err
	}
	start := []byte(prefix)
	if after != "" {
		key, e := hex.DecodeString(after)
		if e != nil || !strings.HasPrefix(string(key), prefix) {
			return after, 0, false, errors.New("invalid future reset cursor")
		}
		start = append(key, 0)
	}
	type entry struct {
		key     []byte
		version uint64
	}
	var rows []entry
	next = after
	fence := s.store.policy.WriteFence()
	err = s.store.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(prefix)
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek(start); it.ValidForPrefix(opts.Prefix) && len(rows) < limit; it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := it.Item().KeyCopy(nil)
			rows = append(rows, entry{key, it.Item().Version()})
			next = hex.EncodeToString(key)
		}
		done = !it.ValidForPrefix(opts.Prefix)
		return nil
	})
	if err != nil {
		return after, 0, false, err
	}
	scanned = len(rows)
	if len(rows) == 0 {
		return next, 0, done, fence()
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	err = s.store.update(func(tx *badger.Txn) error {
		for _, row := range rows {
			if e := ctx.Err(); e != nil {
				return e
			}
			item, e := tx.Get(row.key)
			if errors.Is(e, badger.ErrKeyNotFound) {
				continue
			}
			if e != nil {
				return e
			}
			if item.Version() != row.version {
				return errors.New("scheduled work changed during native restoration")
			}
			if e = tx.Delete(row.key); e != nil {
				return e
			}
		}
		return fence()
	})
	if err != nil {
		return after, scanned, false, err
	}
	return next, scanned, done, nil
}
