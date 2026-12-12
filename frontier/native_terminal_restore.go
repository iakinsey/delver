package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
)

// NativeTerminalRestore carries scheduling metadata only. Active deliveries
// take precedence; future-only records do not invent a completed observation.
type NativeTerminalRestore struct {
	Request                                                            message.FetcherRequest
	RetentionFrom                                                      int64
	FutureDue                                                          int64
	FutureOnly, Active, Failed, Excluded, DetailsExpired, DedupExpired bool
	Origins                                                            []int64
	NormalPinned, Repeated                                             bool
}

// RestoreNativeTerminals projects exact retention and future obligations after
// queue ownership has been restored. The enclosing paused operation owns the
// source generation, old scheduled-work reset, and its durable page cursor.
func (s *MigrationSource) RestoreNativeTerminals(ctx context.Context, job, page string, rows []NativeTerminalRestore) error {
	if job == "" || len(job) > 256 || page == "" || len(page) > 256 || len(rows) < 1 || len(rows) > 128 {
		return errors.New("bounded native terminal restoration and stable identities required")
	}
	payload, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if len(payload) > 4<<20 {
		return errors.New("terminal restoration exceeds metadata bound")
	}
	digest := sha256.Sum256(payload)
	key := fmt.Sprintf("%sterminals/%x", nativeRestorePrefix(job), sha256.Sum256([]byte(page)))
	refs := make([]string, 0, len(rows)*3)
	for _, row := range rows {
		uri, e := Normalize(row.Request.URI, "")
		if e != nil || uri != row.Request.URI || row.Request.Depth < 0 || row.Request.Hops < 0 || len(row.Origins) > 128 || row.FutureDue < 0 {
			return errors.New("invalid terminal restore metadata")
		}
		if !row.Active && !row.FutureOnly && !row.DedupExpired && row.RetentionFrom < 1 {
			return errors.New("terminal retention clock unavailable")
		}
		refs = append(refs, uri, row.Request.Origin, row.Request.ScopeRoot)
	}
	store := s.store
	fence := store.policy.WriteFence()
	return store.policy.GuardMany(refs, func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := store.checkDisk(); err != nil {
			return err
		}
		return store.update(func(tx *badger.Txn) error {
			if item, e := tx.Get([]byte(key)); e == nil {
				raw, e := item.ValueCopy(nil)
				if e != nil {
					return e
				}
				var prior [32]byte
				if e = json.Unmarshal(raw, &prior); e != nil || prior != digest {
					return errors.New("terminal restoration replay changed input")
				}
				return fence()
			} else if !errors.Is(e, badger.ErrKeyNotFound) {
				return e
			}
			for _, row := range rows {
				if e := ctx.Err(); e != nil {
					return e
				}
				if row.Active {
					continue
				}
				if _, e := tx.Get([]byte(nativeRestoreOwnedKey(job, row.Request.URI))); e == nil {
					continue
				} else if !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
				var current Candidate
				e := store.readCandidate(tx, row.Request.URI, &current)
				present := e == nil
				if e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
				if present {
					if e = store.removeRestoredActive(tx, current); e != nil {
						return e
					}
					for _, pair := range []struct {
						life Lifetime
						kind string
					}{{store.params.Retention.CompletedFor, "detail"}, {store.params.Retention.FailedFor, "detail"}, {store.params.Retention.DedupFor, "dedup"}} {
						if current.Terminal > 0 && pair.life > 0 {
							if e = tx.Delete([]byte(expiry(retentionDeadline(current.Terminal, pair.life), pair.kind, current.Request.URI))); e != nil {
								return e
							}
						}
					}
					if e = store.deleteCandidate(tx, current.Request.URI); e != nil {
						return e
					}
				}
				if !row.FutureOnly && !row.DedupExpired {
					if !present {
						var sequence int64
						if e = read(tx, "meta/sequence", &sequence); e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
							return e
						}
						if sequence < 0 || sequence == math.MaxInt64 {
							return errors.New("legacy sequence exhausted during terminal restoration")
						}
						sequence++
						current.Sequence = sequence
						if e = write(tx, "meta/sequence", sequence); e != nil {
							return e
						}
						parsed, _ := url.Parse(row.Request.URI)
						if e = store.noteRestoredURLBudget(tx, row.Request.URI, parsed.Host); e != nil {
							return e
						}
					}
					if current.Discovered == 0 {
						current.Discovered = store.clockNow().UnixNano()
					}
					current.LastFailure = ""
					current.Request = row.Request
					current.Terminal = row.RetentionFrom
					current.NextAttempt = 0
					current.Origins = append([]int64(nil), row.Origins...)
					current.NormalPinned = row.NormalPinned
					current.Repeated = row.Repeated && !row.NormalPinned
					current.State = "completed"
					if row.Failed {
						current.State = "failed"
					}
					if row.Excluded {
						current.State = "excluded"
					}
					if row.DetailsExpired {
						current.State = "dedup"
					}
					if e = store.writeCandidate(tx, current); e != nil {
						return e
					}
					if !row.DetailsExpired {
						life := store.params.Retention.CompletedFor
						if row.Failed {
							life = store.params.Retention.FailedFor
						}
						if life > 0 {
							if e = write(tx, expiry(retentionDeadline(row.RetentionFrom, life), "detail", row.Request.URI), row.Request.URI); e != nil {
								return e
							}
						}
					}
					if life := store.params.Retention.DedupFor; life > 0 {
						if e = write(tx, expiry(retentionDeadline(row.RetentionFrom, life), "dedup", row.Request.URI), row.Request.URI); e != nil {
							return e
						}
					}
				}
				if row.FutureDue > 0 && !row.Excluded {
					entry := revisitEntry{FetcherRequest: row.Request, Origins: append([]int64(nil), row.Origins...), NormalPinned: row.NormalPinned}
					if e = write(tx, revisitKey(row.FutureDue, row.Request.URI), entry); e != nil {
						return e
					}
				}
			}
			if e := write(tx, key, digest); e != nil {
				return e
			}
			return fence()
		})
	})
}

// NativeTerminalRestorePage counts examined records even when current
// protection excludes them. Cursor is an opaque administrative seek token.
type NativeTerminalRestorePage struct {
	Rows             []NativeTerminalRestore
	Cursor           string
	Scanned, Blocked int
	Done             bool
}
type NativeTerminalRestoreReader interface {
	NextPage(context.Context, int) (NativeTerminalRestorePage, error)
	Close() error
}
