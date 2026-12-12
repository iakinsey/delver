package frontier

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

var legacyOrderingPrefixes = []string{"b/", "d/", "hs/", "fb/", "fd/", "fhs/", "rb/", "rd/", "rhs/", "frb/", "frd/", "frhs/", "retry_ready/"}

func (s *Store) OriginCatalogStatus(ctx context.Context) (state OriginCatalogMigration, err error) {
	if err = ctx.Err(); err != nil {
		return state, err
	}
	err = s.view(func(tx *badger.Txn) error { var e error; state, e = readOriginCatalogMigration(tx); return e })
	return state, err
}

// RestoreLegacyOriginCatalog projects the CURRENT state, including work
// completed after activation. The caller must keep workers settled throughout
// restoration; the owning operation checks this before every bounded chunk.
// The registry format fence may only be removed after every store is restored.
func (s *Store) RestoreLegacyOriginCatalog(ctx context.Context, limit int, settled func() error) (state OriginCatalogMigration, err error) {
	if limit < 1 || limit > 128 {
		return state, fmt.Errorf("origin restoration limit must be 1–128")
	}
	if settled == nil {
		return state, fmt.Errorf("settled runtime check is required")
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	if err = settled(); err != nil {
		return state, err
	}
	err = s.policy.GuardMany(nil, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		err := s.update(func(tx *badger.Txn) error {
			var e error
			state, e = readOriginCatalogMigration(tx)
			if e != nil {
				return e
			}
			if state.Version == 0 {
				return nil
			}
			if state.Phase == "building" || state.Phase == "ready" && !state.Selected {
				// Selection never switched; the existing indexes are authoritative.
				state.Phase, state.Selected, state.RestorePhase = "retiring", false, "retiring"
			} else if state.Phase == "ready" {
				if !state.Verified {
					return fmt.Errorf("verify the current projection before restoring legacy indexes")
				}
				state.Phase, state.RestorePhase = "restoring", "checking"
			}
			var prefix string
			switch state.RestorePhase {
			case "checking":
				prefix = "mc/url/"
			case "clearing":
				if state.RestoreNamespace < 0 || state.RestoreNamespace >= len(legacyOrderingPrefixes) {
					return fmt.Errorf("invalid restoration namespace")
				}
				prefix = legacyOrderingPrefixes[state.RestoreNamespace]
			case "projecting":
				prefix = "u/"
				if state.Primary {
					prefix = "mc/url/"
				}
			case "families":
				prefix = "trap/family/"
			case "retiring":
				prefix = "mc/"
			default:
				return fmt.Errorf("unsupported restoration phase %q", state.RestorePhase)
			}
			cursor, e := hex.DecodeString(state.RestoreCursor)
			if e != nil {
				return fmt.Errorf("invalid restoration cursor: %w", e)
			}
			opts := badger.DefaultIteratorOptions
			opts.Prefix = []byte(prefix)
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			defer it.Close()
			start := []byte(prefix)
			if len(cursor) > 0 {
				start = append(cursor, 0)
			}
			it.Seek(start)
			model := originCatalogModel{db: s.db, legacyCeiling: state.LegacyCeiling}
			for count := 0; it.ValidForPrefix(opts.Prefix) && count < limit; it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				key := it.Item().KeyCopy(nil)
				switch state.RestorePhase {
				case "checking":
					var projected, current Candidate
					if e := catalogRead(tx, key, &projected); e != nil {
						return e
					}
					if e := s.policy.Check(projected.Request.URI); errors.Is(e, protection.ErrBlocked) {
						if state.Primary {
							return fmt.Errorf("canonical protection cleanup must finish before legacy restoration")
						}
						break
					} else if e != nil {
						return e
					}
					if state.Primary {
						id, err := model.exactID(tx, projected.Request.URI)
						if err != nil || string(catalogID("mc/url/", id)) != string(key) {
							return fmt.Errorf("invalid canonical identity during restoration")
						}
						current = projected
					} else if e := readStored(tx, "u/"+projected.Request.URI, &current); e != nil {
						return fmt.Errorf("reverse projection contains an unaccounted current record: %w", e)
					}
					if !reflect.DeepEqual(current, projected) {
						return fmt.Errorf("reverse projection differs from current legacy state")
					}
				case "clearing", "retiring":
					if e := tx.Delete(key); e != nil {
						return e
					}
				case "projecting":
					var current Candidate
					if e := read(tx, string(key), &current); e != nil {
						return e
					}
					if e := s.policy.Check(current.Request.URI); errors.Is(e, protection.ErrBlocked) {
						if state.Primary {
							return fmt.Errorf("canonical protection cleanup must finish before legacy restoration")
						}
						break
					} else if e != nil {
						return e
					}
					id, e := model.exactID(tx, current.Request.URI)
					if e != nil {
						return fmt.Errorf("missing current reverse projection identity: %w", e)
					}
					var projected Candidate
					if e := catalogRead(tx, catalogID("mc/url/", id), &projected); e != nil {
						return e
					}
					if !reflect.DeepEqual(current, projected) {
						return fmt.Errorf("current reverse projection differs from authoritative state")
					}
					if e := write(tx, "u/"+projected.Request.URI, projected); e != nil {
						return e
					}
					if projected.Terminal == 0 && (projected.State == "pending" || projected.State == "reserved") {
						if e := scheduleWithSpans(tx, projected, false, s); e != nil {
							return e
						}
					}
				case "families":
					raw, e := it.Item().ValueCopy(nil)
					if e != nil {
						return e
					}
					if compactTrapEncoding(raw) {
						family, e := decodeCompactTrapFamily(raw)
						if e != nil {
							return e
						}
						if e := write(tx, string(key), family); e != nil {
							return e
						}
					}
				}
				state.RestoreCursor = hex.EncodeToString(key)
				state.RestoreRecords++
				count++
			}
			if !it.ValidForPrefix(opts.Prefix) {
				state.RestoreCursor = ""
				switch state.RestorePhase {
				case "checking":
					state.RestorePhase = "clearing"
				case "clearing":
					state.RestoreNamespace++
					if state.RestoreNamespace == len(legacyOrderingPrefixes) {
						state.RestorePhase = "projecting"
					}
				case "projecting":
					state.Primary = false
					state.RestorePhase = "families"
				case "families":
					state.Phase, state.RestorePhase, state.Selected = "retiring", "retiring", false
				case "retiring":
					// No new catalog writes are permitted in this phase. Detect a
					// violated ownership invariant instead of certifying a downgrade.
					remaining := tx.NewIterator(opts)
					remaining.Seek([]byte("mc/"))
					haveRemaining := remaining.ValidForPrefix([]byte("mc/"))
					remaining.Close()
					if haveRemaining {
						return fmt.Errorf("catalog records remain behind retirement cursor")
					}
					if e := tx.Delete([]byte(originCatalogMigrationKey)); e != nil {
						return e
					}
					state.Version, state.Phase, state.RestorePhase = 0, "legacy", "completed"
					return nil
				}
			}
			return write(tx, originCatalogMigrationKey, state)
		})
		if err == nil {
			s.originCatalogSelected.Store(state.Selected)
			if !state.Selected {
				s.retireOriginReadView()
			}
			s.originCatalogEnabled.Store(state.Version != 0)
			s.originCatalogRestoring.Store(state.Phase == "restoring" || state.Phase == "retiring")
		}
		return err
	})
	if err == badger.ErrTxnTooBig && limit > 1 {
		return s.RestoreLegacyOriginCatalog(ctx, limit/2, settled)
	}
	return state, err
}
