package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

type StagedMigrationEntry struct {
	TrapExcluded bool                   `json:"trap_excluded,omitempty"`
	Key          string                 `json:"key"`
	SHA256       string                 `json:"sha256"`
	Request      message.FetcherRequest `json:"request"`
}

type StagedMigrationPage struct {
	Entries []StagedMigrationEntry `json:"entries"`
	Cursor  string                 `json:"cursor"`
	Done    bool                   `json:"done"`
}

// ReadStagedMigrationPage borrows at most 128 old durable discoveries. It does
// not classify, admit, acknowledge, or remove them. The destination must apply
// current protection before committing them, as for any ordinary delivery.
func (s *Store) ReadStagedMigrationPage(ctx context.Context, cursor string, limit int) (page StagedMigrationPage, err error) {
	if limit < 1 || limit > 128 {
		return page, fmt.Errorf("staging migration page limit must be 1–128")
	}
	if cursor != "" && !strings.HasPrefix(cursor, "staged/") {
		return page, fmt.Errorf("invalid staging migration cursor")
	}
	err = s.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte("staged/")
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		start := opts.Prefix
		if cursor != "" {
			start = append([]byte(cursor), 0)
		}
		page.Cursor = cursor
		for it.Seek(start); it.ValidForPrefix(opts.Prefix) && len(page.Entries) < limit; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := string(it.Item().KeyCopy(nil))
			raw, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			var request message.FetcherRequest
			if err = json.Unmarshal(raw, &request); err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			page.Entries = append(page.Entries, StagedMigrationEntry{Key: key, SHA256: hex.EncodeToString(sum[:]), Request: request, TrapExcluded: s.trapBlocked(tx, request.URI)})
			page.Cursor = key
		}
		page.Done = !it.ValidForPrefix(opts.Prefix)
		return ctx.Err()
	})
	return page, err
}

// AckStagedMigrationPage is called only after every destination shard has
// durably committed the corresponding delivery. It keeps zero-count source
// receipts, preventing a delayed old analysis from staging the chunk again.
// A failure rolls back deletion, counters, routing bits, and the source cursor.
func (s *Store) AckStagedMigrationPage(ctx context.Context, page StagedMigrationPage) error {
	if len(page.Entries) < 1 || len(page.Entries) > 128 {
		return fmt.Errorf("staging migration acknowledgment requires 1–128 entries")
	}
	for i, entry := range page.Entries {
		if !strings.HasPrefix(entry.Key, "staged/") || len(entry.SHA256) != 64 || (i > 0 && entry.Key <= page.Entries[i-1].Key) {
			return fmt.Errorf("invalid staging migration acknowledgment")
		}
	}
	if page.Cursor != page.Entries[len(page.Entries)-1].Key {
		return fmt.Errorf("staging migration cursor does not match page")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(func(tx *badger.Txn) error {
		cache := &repeatedAcks{chunks: map[string]repeatedChunk{}}
		for _, entry := range page.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			item, err := tx.Get([]byte(entry.Key))
			if err == badger.ErrKeyNotFound {
				continue
			}
			if err != nil {
				return err
			}
			raw, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != entry.SHA256 {
				return fmt.Errorf("staged migration payload changed before acknowledgment")
			}
			if entry.TrapExcluded {
				var request message.FetcherRequest
				if err := json.Unmarshal(raw, &request); err != nil {
					return err
				}
				if !s.trapBlocked(tx, request.URI) {
					return protection.ErrChanged
				}
				if _, err := s.ackDiscovery(tx, discoveryEntry{key: entry.Key, request: request, parked: true}, cache); err != nil {
					return err
				}
				continue
			}
			if err = tx.Delete([]byte(entry.Key)); err != nil {
				return err
			}
			if err = s.finishDiscoveryReceipt(tx, entry.Key, false, cache); err != nil {
				return err
			}
			if err = increment(tx, "meta/staged", -1); err != nil {
				return err
			}
		}
		if err := s.flushRepeatedAcks(tx, cache); err != nil {
			return err
		}
		var previous string
		if err := read(tx, "migration/origin-first/staging_cursor", &previous); err != nil && err != badger.ErrKeyNotFound {
			return err
		}
		if page.Cursor > previous {
			return write(tx, "migration/origin-first/staging_cursor", page.Cursor)
		}
		return nil
	})
}
