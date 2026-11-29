package queue

import (
	"bytes"
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
)

type StoredContent struct{ Key, Value []byte }
type ContentMaintenance interface {
	CompactStoredContent(context.Context) error
	ReadStoredContent(context.Context, []byte) ([]StoredContent, []byte, bool, error)
	ReplaceStoredContent(context.Context, []byte, []byte, []byte) error
}

// ReadStoredContent uses the owning database handle and a short bounded read
// transaction. Opaque index/counter keys are not interpreted as queue records.
func (s *crawlQueue) ReadStoredContent(ctx context.Context, after []byte) ([]StoredContent, []byte, bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.closed {
		return nil, nil, false, badger.ErrDBClosed
	}
	out := []StoredContent{}
	cursor := append([]byte{}, after...)
	complete := true
	size := 0
	scanned := 0
	err := s.db.View(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.PrefetchValues = false
		it := tx.NewIterator(options)
		defer it.Close()
		start := append(append([]byte{}, after...), 0)
		if len(after) == 0 {
			start = nil
		}
		for it.Seek(start); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			key := item.KeyCopy(nil)
			cursor = key
			scanned++
			record := bytes.HasPrefix(key, []byte(s.params.CrawlID+"\x00")) || bytes.HasPrefix(key, []byte("outputs\x00"+s.params.CrawlID+"\x00"))
			if !record {
				known := false
				for _, prefix := range []string{"pending\x00", "active\x00", "active_ready\x00", "count\x00"} {
					if bytes.HasPrefix(key, []byte(prefix)) {
						known = true
						break
					}
				}
				if !known {
					return fmt.Errorf("unsupported request-queue namespace during content inventory")
				}
			} else {
				if item.ValueSize() > 128<<20 {
					return fmt.Errorf("request-queue record exceeds inspection bound")
				}
				value, e := item.ValueCopy(nil)
				if e != nil {
					return e
				}
				size += len(value)
				out = append(out, StoredContent{Key: key, Value: value})
			}
			if scanned >= 128 || size >= 8<<20 {
				complete = false
				break
			}
		}
		return nil
	})
	return out, cursor, complete, err
}

// A compare-and-set prevents a stale preparation from replacing retry state.
func (s *crawlQueue) ReplaceStoredContent(ctx context.Context, key, before, after []byte) error {
	return s.update(ctx, func(tx *badger.Txn) error {
		item, e := tx.Get(key)
		if e != nil {
			return e
		}
		if e = item.Value(func(current []byte) error {
			if !bytes.Equal(before, current) {
				return fmt.Errorf("stored queue record changed; prepare again")
			}
			return nil
		}); e != nil {
			return e
		}
		return tx.Set(key, after)
	})
}

func (s *crawlQueue) ContentQueuePath() string { return s.params.Path }
