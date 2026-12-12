package frontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v3"
)

const originCatalogFormat = 8
const originCatalogMigrationKey = "migration/origin_catalog"

// OriginCatalogMigration is durable preparation state. Ready means the shadow
// projection is caught up, not that the selector or storage format is active.
type OriginCatalogMigration struct {
	Version          int    `json:"version"`
	Phase            string `json:"phase"`
	Cursor           string `json:"cursor,omitempty"`
	Records          int64  `json:"records"`
	VerifyCursor     string `json:"verify_cursor,omitempty"`
	VerifyRecords    int64  `json:"verify_records"`
	Verified         bool   `json:"verified"`
	Selected         bool   `json:"selected"`
	Primary          bool   `json:"primary,omitempty"`
	Compacted        bool   `json:"compacted,omitempty"`
	CompactCursor    string `json:"compact_cursor,omitempty"`
	CompactRecords   int64  `json:"compact_records,omitempty"`
	LegacyCeiling    uint64 `json:"legacy_ceiling"`
	RestorePhase     string `json:"restore_phase,omitempty"`
	RestoreCursor    string `json:"restore_cursor,omitempty"`
	RestoreNamespace int    `json:"restore_namespace,omitempty"`
	RestoreRecords   int64  `json:"restore_records,omitempty"`
}

// ActivateOriginCatalog changes selection only after bounded preparation and
// verification. The owning Workspace must durably fence older applications
// before this transaction; a standalone caller cannot omit that step.
func (s *Store) ActivateOriginCatalog(ctx context.Context, fence func() error) error {
	if fence == nil {
		return fmt.Errorf("workspace storage-format fence is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fence(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.update(func(tx *badger.Txn) error {
		state, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		if state.Phase != "ready" || !state.Verified {
			return fmt.Errorf("verified origin catalog is required")
		}
		state.Selected = true
		return write(tx, originCatalogMigrationKey, state)
	})
	if err == nil {
		s.originCatalogSelected.Store(true)
		s.refreshOriginReadView()
	}
	return err
}

// VerifyOriginCatalog checks the authoritative projection without retaining the
// URL history in memory. Concurrent mutations continue to update both sides in
// the same transaction; the verification cursor commits with each checked chunk.
func (s *Store) VerifyOriginCatalog(ctx context.Context, limit int) (state OriginCatalogMigration, err error) {
	if limit < 1 || limit > 128 {
		return state, fmt.Errorf("origin catalog verification limit must be 1–128")
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.update(func(tx *badger.Txn) error {
		var err error
		state, err = readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		if state.Phase != "ready" {
			return fmt.Errorf("origin catalog preparation is incomplete")
		}
		if state.Verified {
			return nil
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte("u/")
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		start := "u/"
		if state.VerifyCursor != "" {
			start = state.VerifyCursor + "\x00"
		}
		model := originCatalogModel{db: s.db, legacyCeiling: state.LegacyCeiling}
		n := 0
		for it.Seek([]byte(start)); it.ValidForPrefix(opts.Prefix) && n < limit; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := string(it.Item().Key())
			var original Candidate
			if err := read(tx, key, &original); err != nil {
				return err
			}
			id, err := model.exactID(tx, original.Request.URI)
			if blocked := s.policy.Check(original.Request.URI); errors.Is(blocked, protection.ErrBlocked) {
				// Existing quarantined primary records may still await physical
				// cleanup, but cannot become new scheduling-index entries.
				if err != nil && err != badger.ErrKeyNotFound {
					return err
				}
			} else if blocked != nil {
				return blocked
			} else {
				if err != nil {
					return fmt.Errorf("missing catalog identity during verification: %w", err)
				}
				var projected Candidate
				if err := catalogRead(tx, catalogID("mc/url/", id), &projected); err != nil {
					return err
				}
				if !reflect.DeepEqual(original, projected) {
					return fmt.Errorf("origin catalog projection differs from authoritative record")
				}
				if original.State == "reserved" {
					key := catalogReservedKey(original, id)
					item, e := tx.Get(key)
					if e != nil {
						return fmt.Errorf("missing reserved reference: %w", e)
					}
					raw, e := item.ValueCopy(nil)
					if e != nil {
						return e
					}
					if !bytes.Equal(raw, catalogNumber(id)) {
						return fmt.Errorf("incorrect reserved reference")
					}
					root, e := orderRoot(tx, []byte(catalogReservedPrefix))
					if e != nil {
						return e
					}
					found, value, e := orderLowerBound(tx, root, key)
					if e != nil {
						return e
					}
					if !bytes.Equal(found, key) || value != id {
						return fmt.Errorf("incorrect ordered reserved reference")
					}
				}
				if catalogPending(original) {
					parsed, err := url.Parse(original.Request.URI)
					if err != nil {
						return err
					}
					var origin catalogOrigin
					if err := catalogRead(tx, []byte("mc/origin/"+parsed.Scheme+"://"+parsed.Host), &origin); err != nil {
						return fmt.Errorf("missing catalog origin: %w", err)
					}
					for _, strategy := range catalogStrategies(catalogClass(original)) {
						key := append(catalogQueuePrefix(origin.ID, catalogClass(original), strategy), catalogOrdering(strategy, original)...)
						item, err := tx.Get(key)
						if err != nil {
							return fmt.Errorf("missing origin pending index: %w", err)
						}
						raw, err := item.ValueCopy(nil)
						if err != nil {
							return err
						}
						if !bytes.Equal(raw, catalogNumber(id)) {
							return fmt.Errorf("incorrect origin pending reference")
						}
						root, err := orderRoot(tx, catalogQueuePrefix(origin.ID, catalogClass(original), strategy))
						if err != nil {
							return err
						}
						found, value, err := orderLowerBound(tx, root, key)
						if err != nil {
							return err
						}
						if !bytes.Equal(found, key) || value != id {
							return fmt.Errorf("incorrect ordered pending reference")
						}
					}
				}
			}
			state.VerifyCursor = key
			n++
		}
		state.VerifyRecords += int64(n)
		if !it.ValidForPrefix(opts.Prefix) {
			state.Verified = true
			state.VerifyCursor = ""
		}
		return write(tx, originCatalogMigrationKey, state)
	})
	return state, err
}

func readOriginCatalogMigration(tx *badger.Txn) (state OriginCatalogMigration, err error) {
	err = read(tx, originCatalogMigrationKey, &state)
	if err == badger.ErrKeyNotFound {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if state.Version != originCatalogFormat {
		return state, fmt.Errorf("unsupported origin catalog format %d", state.Version)
	}
	if state.Phase != "building" && state.Phase != "ready" && state.Phase != "restoring" && state.Phase != "retiring" {
		return state, fmt.Errorf("unsupported origin catalog phase %q", state.Phase)
	}
	return state, nil
}

// PrepareOriginCatalog performs at most 128 authoritative records per commit.
// The existing selector remains available; ordinary candidate mutations update
// both representations in their original transaction while preparation runs.
func (s *Store) PrepareOriginCatalog(ctx context.Context, limit int) (state OriginCatalogMigration, err error) {
	if limit < 1 || limit > 128 {
		return state, fmt.Errorf("origin catalog preparation limit must be 1–128")
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	err = s.policy.GuardMany(nil, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		// Set before the transaction, so a failure cannot leave committed migration
		// state with dual writes disabled. A false positive only adds a marker read.
		s.originCatalogEnabled.Store(true)
		return s.update(func(tx *badger.Txn) error {
			var e error
			state, e = readOriginCatalogMigration(tx)
			if e != nil {
				return e
			}
			if state.Phase == "ready" {
				return nil
			}
			if state.Phase == "restoring" || state.Phase == "retiring" {
				return fmt.Errorf("legacy frontier restoration is in progress")
			}
			if state.Version == 0 {
				state = OriginCatalogMigration{Version: originCatalogFormat, Phase: "building"}
				var ceiling uint64
				if err := read(tx, "meta/sequence", &ceiling); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
				state.LegacyCeiling = ceiling
				if err := catalogWrite(tx, []byte("mc/url-sequence"), ceiling); err != nil {
					return err
				}
			}
			options := badger.DefaultIteratorOptions
			options.Prefix = []byte("u/")
			options.PrefetchValues = false
			it := tx.NewIterator(options)
			defer it.Close()
			start := "u/"
			if state.Cursor != "" {
				start = state.Cursor + "\x00"
			}
			rows := make([]Candidate, 0, limit)
			scanned := 0
			for it.Seek([]byte(start)); it.ValidForPrefix(options.Prefix) && scanned < limit; it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				key := string(it.Item().Key())
				var c Candidate
				if e := read(tx, key, &c); e != nil {
					return e
				}
				if key != "u/"+c.Request.URI {
					return fmt.Errorf("invalid primary URL identity during catalog preparation")
				}
				scanned++
				state.Cursor = key
				if e := s.policy.Check(c.Request.URI); errors.Is(e, protection.ErrBlocked) {
					model := originCatalogModel{db: s.db, legacyCeiling: state.LegacyCeiling}
					if e := model.remove(tx, c.Request.URI, s.clockNow().UnixNano()); e != nil {
						return e
					}
					continue
				} else if e != nil {
					return e
				}
				rows = append(rows, c)
			}
			model := originCatalogModel{db: s.db, legacyCeiling: state.LegacyCeiling}
			if e := model.putBatch(tx, rows, s.clockNow().UnixNano()); e != nil {
				return e
			}
			state.Records += int64(scanned)
			if !it.ValidForPrefix(options.Prefix) {
				state.Phase = "ready"
				state.Cursor = ""
			}
			return write(tx, originCatalogMigrationKey, state)
		})
	})
	if err == badger.ErrTxnTooBig && limit > 1 {
		return s.PrepareOriginCatalog(ctx, limit/2)
	}
	return state, err
}

func (s *Store) writeCandidate(tx *badger.Txn, c Candidate) error {
	if s.originCatalogEnabled.Load() {
		state, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		if state.Version != 0 && state.Phase != "retiring" {
			// A policy change can precede physical cleanup. Never create a new
			// shadow copy of work that is already blocked.
			model := originCatalogModel{db: s.db, legacyCeiling: state.LegacyCeiling}
			if err := s.policy.Check(c.Request.URI); errors.Is(err, protection.ErrBlocked) {
				if err := model.remove(tx, c.Request.URI, s.clockNow().UnixNano()); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if err := model.put(tx, c, s.clockNow().UnixNano()); err != nil {
				return err
			}
		}
		if state.Primary && state.Phase != "restoring" {
			return nil
		}
	}
	return write(tx, "u/"+c.Request.URI, c)
}

func (s *Store) deleteCandidate(tx *badger.Txn, uri string) error {
	if s.originCatalogEnabled.Load() {
		state, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		if state.Version != 0 && state.Phase != "retiring" {
			model := originCatalogModel{db: s.db, legacyCeiling: state.LegacyCeiling}
			if err := model.remove(tx, uri, s.clockNow().UnixNano()); err != nil {
				return err
			}
		}
	}
	return tx.Delete([]byte("u/" + uri))
}

func (s *Store) mirrorOriginCooldown(tx *badger.Txn, host string, until int64) error {
	if !s.originCatalogEnabled.Load() {
		return nil
	}
	state, err := readOriginCatalogMigration(tx)
	if err != nil {
		return err
	}
	if state.Phase == "retiring" {
		return nil
	}
	model := originCatalogModel{db: s.db}
	// The legacy cooldown key is host:port scoped. Preserve its effect on both
	// known HTTP schemes without scanning a canonical site's sibling origins.
	for _, scheme := range []string{"http://", "https://"} {
		name := scheme + host
		var origin catalogOrigin
		if err := catalogRead(tx, []byte("mc/origin/"+name), &origin); err == badger.ErrKeyNotFound {
			continue
		} else if err != nil {
			return err
		}
		if err := model.cool(tx, name, until, s.clockNow().UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) writeOriginCooldown(tx *badger.Txn, host string, until int64, ttl time.Duration) error {
	if err := writeTTL(tx, "cool/"+host, until, ttl); err != nil {
		return err
	}
	return s.mirrorOriginCooldown(tx, host, until)
}

func (s *Store) clearOriginCooldown(tx *badger.Txn, host string) error {
	if err := tx.Delete([]byte("cool/" + host)); err != nil {
		return err
	}
	return s.mirrorOriginCooldown(tx, host, 0)
}

func (s *Store) purgeOriginCatalog(ctx context.Context, match func(string) bool) error {
	if !s.originCatalogEnabled.Load() {
		return nil
	}
	if s.originCatalogRestoring.Load() {
		s.mu.Lock()
		err := s.update(func(tx *badger.Txn) error {
			state, err := readOriginCatalogMigration(tx)
			if err != nil {
				return err
			}
			if state.Phase == "retiring" {
				return fmt.Errorf("origin catalog retirement is pending")
			}
			// Encoded seek keys can contain a removed site's identity. Rewind
			// rather than retaining it in maintenance metadata.
			cursor, err := hex.DecodeString(state.RestoreCursor)
			if err != nil {
				return fmt.Errorf("invalid restoration cursor: %w", err)
			}
			key := string(cursor)
			matched := false
			if at := strings.Index(key, "http"); at >= 0 {
				matched = match(key[at:])
			}
			if matched {
				state.RestoreCursor = ""
				return write(tx, originCatalogMigrationKey, state)
			}
			return nil
		})
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	cursor := ""
	for {
		count := 0
		s.mu.Lock()
		err := s.update(func(tx *badger.Txn) error {
			options := badger.DefaultIteratorOptions
			options.Prefix = []byte("mc/origin/")
			options.PrefetchValues = false
			it := tx.NewIterator(options)
			defer it.Close()
			start := "mc/origin/"
			if cursor != "" {
				start = cursor + "\x00"
			}
			for it.Seek([]byte(start)); it.ValidForPrefix(options.Prefix) && count < 128; it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				cursor = string(it.Item().Key())
				count++
				var origin catalogOrigin
				if err := catalogRead(tx, []byte(cursor), &origin); err != nil {
					return err
				}
				if !match(origin.Origin + "/") {
					continue
				}
				for class := byte(0); class < 4; class++ {
					for _, strategy := range catalogStrategies(class) {
						prefix := catalogQueuePrefix(origin.ID, class, strategy)
						pending := tx.NewIterator(badger.IteratorOptions{Prefix: prefix})
						pending.Seek(prefix)
						have := pending.ValidForPrefix(prefix)
						pending.Close()
						if have {
							return fmt.Errorf("blocked origin still has pending catalog work")
						}
						head := append(catalogID("mc/head/", origin.ID), class, strategy)
						if item, err := tx.Get(head); err == nil {
							key, err := item.ValueCopy(nil)
							if err != nil {
								return err
							}
							if err := catalogRemoveReady(tx, key); err != nil {
								return err
							}
						} else if err != badger.ErrKeyNotFound {
							return err
						}
						if err := tx.Delete(head); err != nil {
							return err
						}
					}
				}
				if origin.ReadyAt > 0 {
					if err := tx.Delete(append(catalogID("mc/delay/", uint64(origin.ReadyAt)), catalogNumber(origin.ID)...)); err != nil {
						return err
					}
				}
				if err := tx.Delete(catalogID("mc/origin-id/", origin.ID)); err != nil {
					return err
				}
				if err := tx.Delete([]byte(cursor)); err != nil {
					return err
				}
			}
			state, err := readOriginCatalogMigration(tx)
			if err != nil {
				return err
			}
			changed := false
			if len(state.CompactCursor) > 2 && match(state.CompactCursor[2:]) {
				state.CompactCursor = ""
				changed = true
			}
			if len(state.Cursor) > 2 && match(state.Cursor[2:]) {
				state.Cursor = ""
				changed = true
			}
			if len(state.VerifyCursor) > 2 && match(state.VerifyCursor[2:]) {
				state.VerifyCursor = ""
				state.Verified = false
				state.VerifyRecords = 0
				changed = true
			}
			if changed {
				return write(tx, originCatalogMigrationKey, state)
			}
			return nil
		})
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if count < 128 {
			return nil
		}
	}
}
