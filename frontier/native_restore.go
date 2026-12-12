package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// ReconcileNativeVisited records completed native observations in the retained
// legacy frontier. A visited receipt proves a response, not an HTTP success:
// restore the dedup fact without manufacturing a successful fetch outcome.
// Unvisited known URLs must never be passed here. They may still be present in
// the retained staged backlog and must remain eligible for admission.
func (s *MigrationSource) ReconcileNativeVisited(ctx context.Context, uris []string) error {
	return s.reconcileNativeVisited(ctx, "", uris)
}

// A responded URL can still have a saved output or a retry owned by the
// restored request queue. Its receipt must not retire that delivery.
func (s *MigrationSource) ReconcileNativeVisitedForJob(ctx context.Context, job string, uris []string) error {
	if job == "" || len(job) > 256 {
		return errors.New("stable native restoration job required")
	}
	return s.reconcileNativeVisited(ctx, job, uris)
}

// ReconcileNativeSchedulingForJob restores deduplication without claiming a
// response or success. Owned queued deliveries still take precedence. Finite
// terminal deadlines are restored separately from their exact lifecycle state.
func (s *MigrationSource) ReconcileNativeSchedulingForJob(ctx context.Context, job string, uris []string) error {
	if job == "" || len(job) > 256 {
		return errors.New("stable native restoration job required")
	}
	return s.reconcileNativeVisited(ctx, job, uris)
}

func (s *MigrationSource) reconcileNativeVisited(ctx context.Context, job string, uris []string) error {
	if len(uris) < 1 || len(uris) > 128 {
		return errors.New("native visited restore requires 1–128 URLs")
	}
	refs := append([]string(nil), uris...)
	bytes := 0
	for _, uri := range refs {
		bytes += len(uri)
		if bytes > 4<<20 {
			return errors.New("native visited restore exceeds the bounded metadata size")
		}
		normalized, err := Normalize(uri, "")
		if err != nil || normalized != uri {
			return errors.New("native visited restore requires canonical HTTP URLs")
		}
	}
	store := s.store
	fence := store.policy.WriteFence()
	return store.policy.GuardMany(refs, func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fence(); err != nil {
			return err
		}
		if err := store.checkDisk(); err != nil {
			return err
		}
		return store.update(func(tx *badger.Txn) error {
			for _, uri := range refs {
				if err := ctx.Err(); err != nil {
					return err
				}
				if job != "" {
					if _, err := tx.Get([]byte(nativeRestoreOwnedKey(job, uri))); err == nil {
						continue
					} else if !errors.Is(err, badger.ErrKeyNotFound) {
						return err
					}
				}
				var current Candidate
				err := store.readCandidate(tx, uri, &current)
				if err == nil && current.Terminal != 0 {
					continue // Preserve existing outcome details and replay identity.
				}
				if errors.Is(err, badger.ErrKeyNotFound) {
					var sequence int64
					if e := read(tx, "meta/sequence", &sequence); e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
						return e
					}
					if sequence < 0 || sequence == math.MaxInt64 {
						return errors.New("legacy sequence exhausted during native restoration")
					}
					sequence++
					parsed, _ := url.Parse(uri)
					id := store.nextRequestID()
					current = Candidate{Sequence: sequence, Discovered: store.clockNow().UnixNano(), Request: message.FetcherRequest{URI: uri, Host: parsed.Host, Protocol: types.ProtocolHTTP, RequestID: id, FrontierGeneration: id}}
					if e := write(tx, "meta/sequence", sequence); e != nil {
						return e
					}
					if e := store.noteRestoredURLBudget(tx, uri, parsed.Host); e != nil {
						return e
					}
				} else if err != nil {
					return err
				} else if err := store.removeRestoredActive(tx, current); err != nil {
					return err
				}
				if clearProtectedRequestReferences(&current.Request, func(ref string) bool { return errors.Is(store.policy.Check(ref), protection.ErrBlocked) }) {
					current.NormalPinned, current.Repeated = true, false
				}
				current.State, current.Terminal = "dedup", store.clockNow().UnixNano()
				current.NextAttempt, current.LastFailure = 0, ""
				if err := store.writeCandidate(tx, current); err != nil {
					return err
				}
				if life := store.params.Retention.DedupFor; life != 0 {
					if err := write(tx, expiry(retentionDeadline(current.Terminal, life), "dedup", uri), uri); err != nil {
						return err
					}
				}
			}
			return fence()
		})
	})
}

// Remove only the active ownership of this candidate. Discovery receipts and
// unrelated staged records remain intact. Both visited reconciliation and
// pending reverse projection use the same counter/index transition.
func (s *Store) removeRestoredActive(tx *badger.Txn, c Candidate) error {
	if c.Terminal != 0 {
		return nil
	}
	switch c.State {
	case "pending", "reserved", "dispatched", "retry_wait", "trap_parked":
	default:
		return fmt.Errorf("unsupported active state during native restoration: %q", c.State)
	}
	if err := s.schedule(tx, c, true); err != nil {
		return err
	}
	if err := tx.Delete([]byte(index(c))); err != nil {
		return err
	}
	decrement := func(key string) error {
		var value int64
		if err := read(tx, key, &value); err != nil {
			return err
		}
		if value < 1 {
			return fmt.Errorf("invalid native restoration counter %s", key)
		}
		if value == 1 {
			return tx.Delete([]byte(key))
		}
		return write(tx, key, value-1)
	}
	if c.State == "reserved" {
		if err := tx.Delete([]byte(fmt.Sprintf("reserved/%020d/%s", c.Sequence, c.Request.URI))); err != nil {
			return err
		}
		if err := decrement("meta/reserved"); err != nil {
			return err
		}
	}
	if c.State == "trap_parked" {
		if err := decrement("meta/trap_parked"); err != nil {
			return err
		}
	} else {
		if err := decrement("meta/pending"); err != nil {
			return err
		}
		if err := decrement("site_pending/" + util.SiteKey(c.Request.Host)); err != nil {
			return err
		}
	}
	if c.State == "retry_wait" {
		if c.NextAttempt <= 0 {
			return errors.New("native restoration retry has no due time")
		}
		if err := tx.Delete([]byte(retryKey(c.NextAttempt, c.Request.URI))); err != nil {
			return err
		}
		if err := decrement("meta/retry_pending"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) noteRestoredURLBudget(tx *badger.Txn, uri, host string) error {
	keys := map[string]int{"budget/total": s.params.MaxURLs, "budget/site/" + util.SiteKey(host): s.params.MaxURLsPerOrigin}
	for pattern, limit := range s.params.PatternBudgets {
		if s.patterns[pattern].MatchString(uri) {
			keys["budget/pattern/"+pattern] = limit
		}
	}
	for key, limit := range keys {
		if limit != 0 {
			// These requests already happened. Record consumed credit rather
			// than rejecting history or increasing the configured ceiling.
			if err := increment(tx, key, 1); err != nil {
				return err
			}
		}
	}
	return nil
}

// NativePendingRestore is an administrative transfer, not a new message type.
// Unclaimed work re-enters the ordinary durable staging path. Delayed origins
// retain a conservative cooldown through the existing legacy cooldown keys.
type NativePendingRestore struct {
	Request      message.FetcherRequest
	ReadyAt      int64
	Origins      []int64 `json:",omitempty"`
	NormalPinned bool    `json:",omitempty"`
}

func nativeRestorePrefix(job string) string {
	return fmt.Sprintf("native-restore/%x/", sha256.Sum256([]byte(job)))
}

func nativeRestoreOwnedKey(job, uri string) string {
	return fmt.Sprintf("%sowned/%x", nativeRestorePrefix(job), sha256.Sum256([]byte(uri)))
}

// RestoreNativeDelivery transfers frontier ownership before the ordinary
// request queue is restored. The source remains quiescent until the enclosing
// workspace operation has completed both durable writes. Its job receipt makes
// retries safe and rejects independently saved deliveries for the same URL.
func (s *MigrationSource) RestoreNativeDelivery(ctx context.Context, job, delivery string, request message.FetcherRequest) error {
	return s.restoreNativeDelivery(ctx, job, delivery, request, 0, nil)
}

// An unsent HTTP retry belongs to the frontier's existing delayed stream, not
// to an immediately runnable queue input. DrainRetries advances its attempt
// exactly once when due, using the ordinary generation allocation protocol.
func (s *MigrationSource) RestoreNativeRetry(ctx context.Context, job, delivery string, request message.FetcherRequest, readyAt int64) error {
	if request.Attempt < 1 || readyAt < 1 {
		return errors.New("native retry restoration requires a due time and a positive HTTP attempt")
	}
	return s.restoreNativeDelivery(ctx, job, delivery, request, readyAt, nil)
}

// NativeSchedulingState carries retained provenance across the administrative
// reverse projection. Worker and queue messages remain unchanged.
type NativeSchedulingState struct {
	Origins                []int64
	NormalPinned, Repeated bool
}

func (s *MigrationSource) RestoreNativeDeliveryState(ctx context.Context, job, delivery string, request message.FetcherRequest, state NativeSchedulingState) error {
	return s.restoreNativeDelivery(ctx, job, delivery, request, 0, &state)
}
func (s *MigrationSource) RestoreNativeRetryState(ctx context.Context, job, delivery string, request message.FetcherRequest, readyAt int64, state NativeSchedulingState) error {
	if request.Attempt < 1 || readyAt < 1 {
		return errors.New("native retry restoration requires a due time and a positive HTTP attempt")
	}
	return s.restoreNativeDelivery(ctx, job, delivery, request, readyAt, &state)
}

func (s *MigrationSource) restoreNativeDelivery(ctx context.Context, job, delivery string, request message.FetcherRequest, retryAt int64, scheduling *NativeSchedulingState) error {
	if job == "" || len(job) > 256 || delivery == "" || len(delivery) > 512 || request.RequestID == "" || request.Attempt < 0 || request.Depth < 0 || request.Hops < 0 {
		return errors.New("native delivery restoration requires stable identities and valid traversal")
	}
	if scheduling != nil {
		owned := *scheduling
		owned.Origins = append([]int64(nil), scheduling.Origins...)
		if len(owned.Origins) > 128 {
			return errors.New("native provenance exceeds supported bound")
		}
		for _, id := range owned.Origins {
			if id < 1 {
				return errors.New("invalid native provenance identity")
			}
		}
		scheduling = &owned
	}
	uri, err := Normalize(request.URI, "")
	if err != nil {
		return err
	}
	store := s.store
	fence := store.policy.WriteFence()
	request.URI = uri
	parsed, _ := url.Parse(uri)
	request.Host, request.Protocol = parsed.Host, types.ProtocolHTTP
	if clearProtectedRequestReferences(&request, func(ref string) bool { return errors.Is(store.policy.Check(ref), protection.ErrBlocked) }) && scheduling != nil {
		scheduling.Origins = nil
		scheduling.NormalPinned, scheduling.Repeated = true, false
	}
	identityRequest := request
	identityRequest.QueuedAt = 0
	encoded, err := json.Marshal(struct {
		Delivery   string
		Request    message.FetcherRequest
		RetryAt    int64
		Scheduling *NativeSchedulingState `json:",omitempty"`
	}{delivery, identityRequest, retryAt, scheduling})
	if err != nil || len(encoded) > 4<<20 {
		return errors.New("native delivery exceeds bounded restoration metadata")
	}
	digest := sha256.Sum256(encoded)
	return store.policy.GuardMany([]string{uri, request.Origin, request.ScopeRoot}, func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fence(); err != nil {
			return err
		}
		if err := store.checkDisk(); err != nil {
			return err
		}
		return store.update(func(tx *badger.Txn) error {
			key := nativeRestoreOwnedKey(job, uri)
			var prior [32]byte
			if err := read(tx, key, &prior); err == nil {
				if prior != digest {
					return errors.New("conflicting native deliveries for one restored URL")
				}
				return fence()
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
			var current Candidate
			if err := store.readCandidate(tx, uri, &current); err == nil {
				if err := store.removeRestoredActive(tx, current); err != nil {
					return err
				}
			} else if errors.Is(err, badger.ErrKeyNotFound) {
				var sequence int64
				if e := read(tx, "meta/sequence", &sequence); e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
				if sequence < 0 || sequence == math.MaxInt64 {
					return errors.New("legacy sequence exhausted during native delivery restoration")
				}
				current.Sequence = sequence + 1
				if err := write(tx, "meta/sequence", current.Sequence); err != nil {
					return err
				}
				if err := store.noteRestoredURLBudget(tx, uri, parsed.Host); err != nil {
					return err
				}
			} else {
				return err
			}
			// The request is already admitted. It must not pass through fresh
			// selection, budget charging, or generation allocation again.
			current.Request, current.State, current.Terminal = request, "dispatched", 0
			if scheduling != nil {
				current.Origins = append([]int64(nil), scheduling.Origins...)
				current.NormalPinned = scheduling.NormalPinned
				current.Repeated = scheduling.Repeated && !scheduling.NormalPinned
			}
			current.NextAttempt, current.LastFailure = 0, ""
			current.ExclusionPolicy = ""
			if current.Discovered == 0 {
				current.Discovered = store.clockNow().UnixNano()
			}
			if err := increment(tx, "meta/pending", 1); err != nil {
				return err
			}
			if err := increment(tx, "site_pending/"+util.SiteKey(parsed.Host), 1); err != nil {
				return err
			}
			if retryAt > 0 {
				current.State, current.NextAttempt = "retry_wait", retryAt
				current.Request.Attempt--
				if err := write(tx, retryKey(retryAt, uri), uri); err != nil {
					return err
				}
				if err := increment(tx, "meta/retry_pending", 1); err != nil {
					return err
				}
			}
			if err := store.writeCandidate(tx, current); err != nil {
				return err
			}
			if err := write(tx, key, digest); err != nil {
				return err
			}
			return fence()
		})
	})
}

// StageNativePending atomically replaces old URL ownership with durable staged
// ownership. Fresh requests receive new legacy delivery generations on admission
// so a completed queue receipt from the forward migration cannot swallow them.
// The returned flags identify old queue inputs that may be retired; an already
// restored delivery for the same URL must not be suppressed by fresh provenance.
func (s *MigrationSource) StageNativePending(ctx context.Context, job, batch string, entries []NativePendingRestore) ([]bool, error) {
	if job == "" || batch == "" || len(job) > 256 || len(batch) > 256 || len(entries) < 1 || len(entries) > 128 {
		return nil, errors.New("stable restore identities and 1–128 pending records required")
	}
	for _, entry := range entries {
		if len(entry.Origins) > 0 || entry.NormalPinned {
			return s.stageNativeProvenance(ctx, job, batch, entries)
		}
	}
	store := s.store
	hasBudget := store.params.MaxURLs != 0 || store.params.MaxURLsPerOrigin != 0
	for _, limit := range store.params.PatternBudgets {
		hasBudget = hasBudget || limit != 0
	}
	if hasBudget {
		return nil, errors.New("native pending restoration with aggregate URL budgets requires prepaid admission support")
	}
	fence := store.policy.WriteFence()
	entries = append([]NativePendingRestore(nil), entries...)
	refs := []string{}
	for i := range entries {
		r := &entries[i].Request
		uri, err := Normalize(r.URI, "")
		if err != nil || r.Depth < 0 || r.Hops < 0 || r.Attempt != 0 || entries[i].ReadyAt < 0 {
			return nil, errors.New("fresh pending restoration requires valid URLs, traversal and attempt zero")
		}
		r.URI = uri
		clearProtectedRequestReferences(r, func(ref string) bool { return errors.Is(store.policy.Check(ref), protection.ErrBlocked) })
		refs = append(refs, uri, r.Origin, r.ScopeRoot)
		r.RequestID, r.FrontierGeneration = "", ""
		r.QueuedAt = 0 // Durable staging is not a delivery lease.
	}
	payload, err := json.Marshal(entries)
	if err != nil || len(payload) > 4<<20 {
		return nil, errors.New("pending restoration exceeds bounded metadata size")
	}
	digest := sha256.Sum256(payload)
	chunk := fmt.Sprintf("%sbatch/%x", nativeRestorePrefix(job), sha256.Sum256([]byte(batch)))
	discovery := fmt.Sprintf("%x", sha256.Sum256([]byte(job+"/native-pending/"+batch)))
	canRetire := make([]bool, len(entries))
	err = store.policy.GuardMany(refs, func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fence(); err != nil {
			return err
		}
		if err := store.checkDisk(); err != nil {
			return err
		}
		return store.update(func(tx *badger.Txn) error {
			for i, entry := range entries {
				_, e := tx.Get([]byte(nativeRestoreOwnedKey(job, entry.Request.URI)))
				if e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
				canRetire[i] = errors.Is(e, badger.ErrKeyNotFound)
			}
			if old, err := tx.Get([]byte(chunk)); err == nil {
				raw, err := old.ValueCopy(nil)
				if err != nil {
					return err
				}
				var prior [32]byte
				if err = json.Unmarshal(raw, &prior); err != nil || prior != digest {
					return errors.New("native pending restore batch changed during replay")
				}
				return fence()
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
			for i, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if canRetire[i] {
					var current Candidate
					if err := store.readCandidate(tx, entry.Request.URI, &current); err == nil {
						if err = store.removeRestoredActive(tx, current); err != nil {
							return err
						}
						for _, pair := range []struct {
							life Lifetime
							kind string
						}{{store.params.Retention.CompletedFor, "detail"}, {store.params.Retention.FailedFor, "detail"}, {store.params.Retention.DedupFor, "dedup"}} {
							if current.Terminal != 0 && pair.life != 0 {
								if err := tx.Delete([]byte(expiry(retentionDeadline(current.Terminal, pair.life), pair.kind, entry.Request.URI))); err != nil {
									return err
								}
							}
						}
						if err = store.deleteCandidate(tx, entry.Request.URI); err != nil {
							return err
						}
					} else if !errors.Is(err, badger.ErrKeyNotFound) {
						return err
					}
				}
				if entry.ReadyAt > store.clockNow().UnixNano() {
					parsed, _ := url.Parse(entry.Request.URI)
					var previous int64
					if err := read(tx, "cool/"+parsed.Host, &previous); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
						return err
					}
					if entry.ReadyAt > previous {
						if err := store.writeOriginCooldown(tx, parsed.Host, entry.ReadyAt, time.Duration(entry.ReadyAt-store.clockNow().UnixNano())+time.Second); err != nil {
							return err
						}
					}
				}
				if err := write(tx, fmt.Sprintf("staged/%s/%08d", discovery, i), entry.Request); err != nil {
					return err
				}
			}
			if err := increment(tx, "meta/staged", int64(len(entries))); err != nil {
				return err
			}
			if err := write(tx, "discovery/"+discovery+"/00000000", len(entries)); err != nil {
				return err
			}
			if store.hasRepeated.Load() {
				if err := store.routeRepeatedChunk(tx, "discovery/"+discovery+"/00000000"); err != nil {
					return err
				}
			}
			if err := write(tx, chunk, digest); err != nil {
				return err
			}
			return fence()
		})
	})
	if err != nil {
		return nil, err
	}
	return canRetire, nil
}
