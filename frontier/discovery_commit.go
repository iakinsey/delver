package frontier

import (
	"context"
	"errors"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/util"
)

// Commit admissions, retained deferrals, and receipts in the same existing DB.
// Authoritative rejections roll back the window before the legacy fallback.
func (s *Store) commitDiscoveryWindow(ctx context.Context, entries []discoveryEntry, previous string) (int, bool, error) {
	if len(entries) < 1 || len(entries) > 128 {
		return 0, false, nil
	}
	uris := make([]string, 0, len(entries))
	references := map[string]error{}
	for n := range entries {
		e := &entries[n]
		if e.stale {
			continue
		}
		if e.request.Depth < 0 || e.request.Hops < 0 {
			return 0, false, nil
		}
		if e.excluded {
			continue
		}
		uri, err := Normalize(e.request.URI, "")
		if err != nil || uri != e.request.URI {
			return 0, false, nil
		}
		refs, err := s.admissionReferences(&e.request, references)
		if err != nil {
			return 0, true, err
		}
		uris = append(uris, refs...)
	}
	consumed := 0
	err := s.policy.GuardMany(uniqueAdmissionReferences(uris), func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.checkDisk(); err != nil {
			return err
		}
		return s.update(func(tx *badger.Txn) error {
			var pending int
			if err := repeatedRead(tx, "meta/pending", &pending); err != nil {
				return err
			}
			available := s.params.MaxPending - pending
			hosts := map[string]int{}
			known := map[string]bool{}
			cache := newRepeatedClassifier(s, tx)
			routing := &repeatedAcks{chunks: map[string]repeatedChunk{}}
			completed := make([]discoveryEntry, 0, len(entries))
			attempted := [2]discoveryEntry{}
			last := ""
			deferrals := 0
			skipped := int64(0)
			for _, e := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				last = e.key
				if e.route != "" {
					attempted[e.routeClass] = e
				}
				if !e.stale && !e.excluded && !e.parked {
					e.host = util.SiteKey(e.request.URI)
					if _, ok := hosts[e.host]; !ok {
						var count int
						if err := repeatedRead(tx, "site_pending/"+e.host, &count); err != nil {
							return err
						}
						hosts[e.host] = s.params.MaxPendingPerOrigin - count
					}
					if !e.capacityKnown {
						if err := s.classifyAdmissionCapacity(tx, &e, known); err != nil {
							return err
						}
					}
					if (available <= 0 || hosts[e.host] <= 0) && admissionEntryNeedsSlot(e, known) {
						deferrals++
						continue
					}
					used := false
					if err := s.admitTx(tx, e.request, &used, cache); err != nil {
						return err
					}
					e.noSlot = !used
					if used {
						known[e.request.URI] = true
						available--
						hosts[e.host]--
					}
				}
				if !e.stale {
					consumed++
				}
				if e.excluded {
					e.parked = false
				}
				counted, err := s.ackDiscovery(tx, e, routing)
				if err != nil {
					return err
				}
				if counted {
					skipped++
				}
				completed = append(completed, e)
			}
			if err := s.flushRepeatedAcks(tx, routing); err != nil {
				return err
			}
			if skipped > 0 {
				if err := increment(tx, "meta/policy_skips", skipped); err != nil {
					return err
				}
			}
			return s.checkpointDiscoveryProgress(tx, completed, previous, last, deferrals, attempted[:]...)
		})
	})
	if err != nil {
		if errors.Is(err, ErrCapacity) || errors.Is(err, ErrRejected) || errors.Is(err, ErrTrapExcluded) || errors.Is(err, badger.ErrTxnTooBig) || errors.Is(err, protection.ErrBlocked) || errors.Is(err, protection.ErrChanged) {
			return 0, false, nil
		}
		return 0, true, err
	}
	s.publicationMetric("discovery_atomic_windows", 1)
	s.publicationMetric("discovery_atomic_records", int64(consumed))
	return consumed, true, nil
}

// Progress is committed with the corresponding receipt updates.
func (s *Store) checkpointDiscoveryProgress(tx *badger.Txn, entries []discoveryEntry, previous, last string, deferrals int, attempted ...discoveryEntry) error {
	rotation := int64(deferrals)
	for _, entry := range entries {
		if entry.stale || entry.excluded || entry.rejected || entry.parked || entry.noSlot {
			rotation++
		}
	}
	for _, e := range attempted {
		if err := s.checkpointRepeatedRoute(tx, e); err != nil {
			return err
		}
	}
	var current string
	if err := read(tx, "meta/staged_cursor", &current); err != nil && err != badger.ErrKeyNotFound {
		return err
	}
	// An overlapping pass must not rewind another caller's cursor.
	// Equality also permits normal wrap-around.
	if current == previous && last != "" {
		if err := write(tx, "meta/staged_cursor", last); err != nil {
			return err
		}
	}
	if s.hasRepeated.Load() && rotation > 0 {
		if err := increment(tx, "repeated/stage_deferral_step", rotation); err != nil {
			return err
		}
	}
	if deferrals > 0 {
		return increment(tx, "meta/capacity_deferrals", int64(deferrals))
	}
	return nil
}
