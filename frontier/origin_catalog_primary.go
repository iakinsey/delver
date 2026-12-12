package frontier

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

// Once cut over, the numeric-ID catalog owns candidate payloads. Legacy point
// lookups remain an internal compatibility convention, not another stored copy.
func read(tx *badger.Txn, key string, value interface{}) error {
	return readStored(tx, key, value)
}

func (s *Store) readCandidate(tx *badger.Txn, uri string, candidate interface{}) error {
	if s.originCatalogEnabled.Load() {
		state, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		if state.Primary {
			model := originCatalogModel{}
			_, current, err := model.lookupCandidate(tx, uri)
			if err == nil {
				switch target := candidate.(type) {
				case *Candidate:
					*target = current
				case *admissionCandidate:
					target.Terminal, target.State, target.ExclusionPolicy = current.Terminal, current.State, current.ExclusionPolicy
					target.Request.Depth, target.Request.Hops = current.Request.Depth, current.Request.Hops
				default:
					return fmt.Errorf("unsupported canonical candidate projection")
				}
			}
			return err
		}
	}
	return readStored(tx, "u/"+uri, candidate)
}

func primaryPrefix(tx *badger.Txn) (string, error) {
	state, err := readOriginCatalogMigration(tx)
	if state.Primary {
		return "mc/url/", err
	}
	return "u/", err
}

func primarySeek(prefix, cursor string) (string, error) {
	if prefix != "mc/url/" {
		return cursor, nil
	}
	if !strings.HasPrefix(cursor, "id:") {
		return "", nil
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(cursor, "id:"))
	if err != nil || !strings.HasPrefix(string(raw), prefix) {
		return "", fmt.Errorf("invalid primary cursor")
	}
	return string(raw), nil
}

func primaryCursor(prefix, key string) string {
	if prefix == "mc/url/" {
		return "id:" + hex.EncodeToString([]byte(key))
	}
	return key
}

// CompactOriginCatalog retires redundant legacy payloads after the owner has
// activated and verified the numeric-ID projection. Every pass is restartable;
// quarantined legacy records stay under the existing purge owner's control.
func (s *Store) CompactOriginCatalog(ctx context.Context, limit int) (state OriginCatalogMigration, err error) {
	if limit < 1 || limit > 128 {
		return state, fmt.Errorf("origin compaction limit must be 1–128")
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	err = s.policy.GuardMany(nil, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.update(func(tx *badger.Txn) error {
			var err error
			state, err = readOriginCatalogMigration(tx)
			if err != nil {
				return err
			}
			if state.Phase != "ready" || !state.Selected || !state.Verified {
				return fmt.Errorf("active verified origin catalog is required")
			}
			if state.Compacted {
				return nil
			}
			cutover := !state.Primary
			if cutover {
				state.Primary = true
				// An off-mode pass formerly traversed URL keys. Restart its
				// idempotent classification pass using the numeric-ID cursor.
				var routing RepeatedRouting
				if err := read(tx, "repeated/routing", &routing); err == nil {
					if routing.Phase == "pending" && s.repeatedSettings().Mode == "off" {
						routing.Cursor = ""
						if err := write(tx, "repeated/routing", routing); err != nil {
							return err
						}
					}
				} else if err != badger.ErrKeyNotFound {
					return err
				}
			}
			options := badger.DefaultIteratorOptions
			options.Prefix, options.PrefetchValues = []byte("u/"), false
			it := tx.NewIterator(options)
			defer it.Close()
			start := "u/"
			if state.CompactCursor != "" {
				start = state.CompactCursor + "\x00"
			}
			model := originCatalogModel{}
			n := 0
			for it.Seek([]byte(start)); it.ValidForPrefix(options.Prefix) && n < limit; it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				key := string(it.Item().Key())
				var legacy Candidate
				if err := readStored(tx, key, &legacy); err != nil {
					return err
				}
				if blocked := s.policy.Check(legacy.Request.URI); errors.Is(blocked, protection.ErrBlocked) {
					// Cleanup must decrement the existing counters and remove
					// all other references; compaction must not do half a purge.
				} else if blocked != nil {
					return blocked
				} else {
					id, err := model.exactID(tx, legacy.Request.URI)
					if err != nil {
						return fmt.Errorf("missing canonical candidate: %w", err)
					}
					var current Candidate
					if err := catalogRead(tx, catalogID("mc/url/", id), &current); err != nil {
						return err
					}
					// Before the first cutover transaction commits, both copies
					// must agree. Later legacy copies may legitimately be stale.
					if cutover && !reflect.DeepEqual(legacy, current) {
						return fmt.Errorf("candidate changed before canonical cutover")
					}
					if err := tx.Delete([]byte(key)); err != nil {
						return err
					}
				}
				state.CompactCursor = key
				state.CompactRecords++
				n++
			}
			if !it.ValidForPrefix(options.Prefix) {
				state.Compacted, state.CompactCursor = true, ""
			}
			return write(tx, originCatalogMigrationKey, state)
		})
	})
	if err == badger.ErrTxnTooBig && limit > 1 {
		return s.CompactOriginCatalog(ctx, limit/2)
	}
	return state, err
}
