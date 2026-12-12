package queue

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

type purgeQueueRow struct{ key, value []byte }

// Prepare clean batches outside the publication writer. Match against copied
// committed values, then verify exact keys and bytes under the writer lock.
// Concurrent changes fall back to ordinary cleanup. Bound the copied batch to
// 128 records and 2 MiB, admitting one larger supported record for progress.
func (s *crawlQueue) cleanPurgeBatch(ctx context.Context, cursor []byte, match func(string) bool) (last []byte, count int, clean, finished bool, err error) {
	start := cursor
	if len(start) > 0 {
		start = append(append([]byte(nil), cursor...), 0)
	}
	var rows []purgeQueueRow
	err = func() error {
		s.dbMu.RLock()
		defer s.dbMu.RUnlock()
		if s.closed {
			return badger.ErrDBClosed
		}
		return s.db.View(func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			defer it.Close()
			size := int64(0)
			for it.Seek(start); it.Valid() && len(rows) < 128; it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				item := it.Item()
				if len(rows) > 0 && size+item.ValueSize() > 2<<20 {
					break
				}
				raw, e := item.ValueCopy(nil)
				if e != nil {
					return e
				}
				rows = append(rows, purgeQueueRow{item.KeyCopy(nil), raw})
				size += int64(len(raw))
			}
			finished = !it.Valid()
			return nil
		})
	}()
	if err != nil {
		return
	}
	count = len(rows)
	last = cursor
	if count > 0 {
		last = rows[count-1].key
	}
	for _, row := range rows {
		if err = ctx.Err(); err != nil {
			return
		}
		if !json.Valid(row.value) {
			continue
		}
		var changed bool
		_, changed, err = protection.SanitizeJSON(row.value, match)
		if err != nil || changed {
			return
		}
	}
	// Same lifetime -> writer lock order as ordinary mutation. No recursive
	// lifetime read lock: Close may already be waiting for this lease.
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.closed {
		err = badger.ErrDBClosed
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	clean = true
	err = s.db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		it.Seek(start)
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !it.Valid() || !bytes.Equal(it.Item().Key(), row.key) {
				clean = false
				return nil
			}
			if e := it.Item().Value(func(raw []byte) error {
				if !bytes.Equal(raw, row.value) {
					clean = false
				}
				return nil
			}); e != nil {
				return e
			}
			if !clean {
				return nil
			}
			it.Next()
		}
		if finished && it.Valid() {
			clean = false
		}
		return nil
	})
	return
}
