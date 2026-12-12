package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// StageDiscovery durably transfers discovery ownership from an analysis inbox.
// Chunk markers make replay safe without a transaction proportional to link count.
func (s *Store) StageDiscovery(ctx context.Context, id string, requests []message.FetcherRequest) error {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	for start := 0; start < len(requests); start += 128 {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + 128
		if end > len(requests) {
			end = len(requests)
		}
		if e := s.policy.HealthError(); e != nil {
			return e
		}
		blocked := map[int]bool{}
		uris := []string{}
		for i := start; i < end; i++ {
			if requests[i].Depth < 0 || requests[i].Hops < 0 {
				return fmt.Errorf("negative traversal depth")
			}
			if _, e := Normalize(requests[i].URI, ""); e != nil {
				return e
			}
			blocked[i] = errors.Is(s.policy.Check(requests[i].URI), protection.ErrBlocked)
			if !blocked[i] {
				uris = append(uris, requests[i].URI)
				if requests[i].Origin != "" {
					uris = append(uris, requests[i].Origin)
				}
			}
		}
		coalesced := int64(0)
		commit := func(coalesce bool) error {
			coalesced = 0
			return s.policy.GuardMany(uris, func() error {
				s.mu.Lock()
				defer s.mu.Unlock()
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := s.checkDisk(); err != nil {
					return err
				}
				return s.update(func(tx *badger.Txn) error {
					marker := fmt.Sprintf("discovery/%s/%08d", digest, start)
					if _, err := tx.Get([]byte(marker)); err == nil {
						return nil
					} else if err != badger.ErrKeyNotFound {
						return err
					}
					remaining, skipped := 0, 0
					var classification *repeatedClassifier
					if coalesce {
						classification = newRepeatedClassifier(s, tx)
					}
					for i := start; i < end; i++ {
						if err := ctx.Err(); err != nil {
							return err
						}
						if s.trapBlocked(tx, requests[i].URI) || blocked[i] || len(s.params.ExcludedExtensions) > 0 && util.URLFileExcluded(requests[i].URI, s.params.ExcludedExtensions) {
							// Preserve admission validation before accepting an excluded input.
							if requests[i].Depth < 0 || requests[i].Hops < 0 {
								return fmt.Errorf("negative traversal depth")
							}
							if _, err := Normalize(requests[i].URI, ""); err != nil {
								return err
							}
							skipped++
							continue
						}
						if coalesce {
							consumed, err := s.coalesceKnownDiscovery(tx, requests[i], classification)
							if err != nil {
								return err
							}
							if consumed {
								coalesced++
								continue
							}
						}
						key := fmt.Sprintf("staged/%s/%08d", digest, i)
						if err := write(tx, key, requests[i]); err != nil {
							return err
						}
						remaining++
					}
					if skipped > 0 {
						if err := increment(tx, "meta/policy_skips", int64(skipped)); err != nil {
							return err
						}
					}
					if remaining == 0 {
						return writeTTL(tx, marker, 0, time.Duration(s.params.Retention.DedupFor))
					}
					if err := increment(tx, "meta/staged", int64(remaining)); err != nil {
						return err
					}
					if err := write(tx, marker, remaining); err != nil {
						return err
					}
					if s.hasRepeated.Load() {
						return s.routeRepeatedChunk(tx, marker)
					}
					return nil
				})
			})
		}
		native := s.originCatalogSelected.Load()
		err := commit(native)
		if native && errors.Is(err, badger.ErrTxnTooBig) {
			// A retained canonical payload can be much larger than this incoming
			// discovery. Roll back all merges and keep the original small staged
			// transfer; its existing admission path splits oversized mutations.
			err = commit(false)
		}
		if errors.Is(err, protection.ErrBlocked) {
			return protection.ErrChanged
		}
		if err != nil {
			return s.storageError(err)
		}
		if coalesced > 0 {
			s.publicationMetric("discovery_coalesced", coalesced)
		}
	}
	return nil
}

// The canonical catalog already provides exact URL identity. A discovery that
// cannot change traversal state needs only its provenance merged and the chunk
// receipt committed; writing another staged payload would defer the same no-op
// until a later admission pass. Better paths and changed exclusion policies
// retain ordinary staging, including its capacity and recovery behavior.
func (s *Store) coalesceKnownDiscovery(tx *badger.Txn, request message.FetcherRequest, cache *repeatedClassifier) (bool, error) {
	uri, err := Normalize(request.URI, "")
	if err != nil {
		return false, err
	}
	request.URI = uri
	var current Candidate
	if err := s.readCandidate(tx, uri, &current); err == badger.ErrKeyNotFound {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if !frontiermodel.CoalescibleDiscovery(current, request, s.exclusionPolicy) {
		return false, nil
	}
	return true, s.updateRepeatedCandidate(tx, &current, request.Origin, cache)
}

// DrainDiscovery uses a bounded rotating window. Capacity hints are local to
// this pass; admit still enforces both limits in its own atomic transaction.
func (s *Store) DrainDiscovery(ctx context.Context, limit int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if limit < 1 {
		return 0, fmt.Errorf("discovery limit must be positive")
	}
	entries := []discoveryEntry{}
	hosts := map[string]int{}
	known := map[string]bool{}
	available := 0
	var staged int64
	cursor := ""
	readStarted := time.Now()
	err := s.boundedReadView(func(tx *badger.Txn) error {
		if err := repeatedRead(tx, "meta/staged", &staged); err != nil {
			return err
		}
		if staged == 0 {
			return nil
		}
		var pending int
		if err := read(tx, "meta/pending", &pending); err != nil && err != badger.ErrKeyNotFound {
			return err
		}
		available = s.params.MaxPending - pending
		if s.hasRepeated.Load() {
			routed, ready, err := s.repeatedDiscoveryWindow(tx, limit)
			if err != nil {
				return err
			}
			if ready {
				for _, e := range routed {
					if e.stale {
						entries = append(entries, e)
						continue
					}
					uri, err := Normalize(e.request.URI, "")
					if err != nil {
						return err
					}
					e.request.URI = uri
					u, _ := url.Parse(uri)
					e.host = util.SiteKey(u.Host)
					if _, ok := hosts[e.host]; !ok {
						var n int
						if err := repeatedRead(tx, "site_pending/"+e.host, &n); err != nil {
							return err
						}
						hosts[e.host] = s.params.MaxPendingPerOrigin - n
					}
					if err := s.classifyAdmissionCapacity(tx, &e, known); err != nil {
						return err
					}
					e.parked = s.trapBlocked(tx, e.request.URI)
					entries = append(entries, e)
				}
				return nil
			}
		}
		if err := read(tx, "meta/staged_cursor", &cursor); err != nil && err != badger.ErrKeyNotFound {
			return err
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		scan := func(start, stop string) error {
			for it.Seek([]byte(start)); it.ValidForPrefix([]byte("staged/")) && len(entries) < limit; it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				key := string(it.Item().Key())
				if stop != "" && key >= stop {
					break
				}
				var request message.FetcherRequest
				if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &request) }); err != nil {
					return err
				}
				uri, err := Normalize(request.URI, "")
				if err != nil {
					return err
				}
				request.URI = uri
				u, _ := url.Parse(uri)
				host := util.SiteKey(u.Host)
				if _, ok := hosts[host]; !ok {
					var n int
					if err := read(tx, "site_pending/"+host, &n); err != nil && err != badger.ErrKeyNotFound {
						return err
					}
					hosts[host] = s.params.MaxPendingPerOrigin - n
				}
				entry := discoveryEntry{key: key, request: request, host: host, parked: s.trapBlocked(tx, uri)}
				if err := s.classifyAdmissionCapacity(tx, &entry, known); err != nil {
					return err
				}
				entries = append(entries, entry)
			}
			return nil
		}
		if cursor != "" {
			if err := scan(cursor+"\x00", ""); err != nil {
				return err
			}
		}
		if len(entries) < limit {
			stop := ""
			if cursor != "" {
				stop = cursor + "\x00"
			}
			return scan("staged/", stop)
		}
		return nil
	})
	s.publisherDuration("publisher_discovery_read", time.Since(readStarted))
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, nil
	}
	admissionStarted := time.Now()
	admissionMeasured := false
	defer func() {
		if !admissionMeasured {
			s.publisherDuration("publisher_discovery_admit", time.Since(admissionStarted))
		}
	}()
	// Known exclusions must not make unrelated records lose their batch. The
	// ordinary path and final write fences still recheck the current policy.
	for i := range entries {
		if entries[i].stale {
			continue
		}
		err := s.policy.Check(entries[i].request.URI)
		if err != nil && !errors.Is(err, protection.ErrBlocked) {
			return 0, err
		}
		entries[i].excluded = errors.Is(err, protection.ErrBlocked) || util.URLFileExcluded(entries[i].request.URI, s.params.ExcludedExtensions)
	}
	if available <= 0 && staged <= int64(len(entries)) {
		// A complete, capacity-dependent window needs no cursor write while
		// full. Larger windows still rotate to reach neutral work behind it.
		neutral := false
		for _, entry := range entries {
			neutral = neutral || entry.stale || entry.routeOnly || entry.excluded || entry.parked || !admissionEntryNeedsSlot(entry, known)
		}
		if !neutral {
			return 0, nil
		}
	}
	// Commit one bounded window together, including retained capacity deferrals.
	// Authoritative rejections still roll back into the existing fallback.
	if len(entries) <= 128 {
		count, handled, err := s.commitDiscoveryWindow(ctx, entries, cursor)
		if handled {
			s.publisherDuration("publisher_discovery_admit", time.Since(admissionStarted))
			admissionMeasured = true
			return count, err
		}
	}
	completed := []discoveryEntry{}
	consumed, deferrals := 0, 0
	last := ""
	attempted := [2]discoveryEntry{}
	var batched map[string]bool
	batchEnd := 0
	for at, e := range entries {
		if at >= batchEnd {
			end := min(len(entries), at+128)
			rows, n := capacityAdmissionWindow(entries[at:end], hosts, available, known)
			batchEnd = at + n
			batched, err = s.batchAdmissions(ctx, rows)
			if err != nil {
				return consumed, err
			}
		}
		if err := ctx.Err(); err != nil {
			return consumed, err
		}
		last = e.key
		if e.route != "" {
			attempted[e.routeClass] = e
		}
		if e.stale {
			completed = append(completed, e)
			continue
		}
		// Old staged records may predate this policy. Count and remove them in
		// the same acknowledgment transaction, never through per-record admit.
		policyError := s.policy.Check(e.request.URI)
		if policyError != nil && !errors.Is(policyError, protection.ErrBlocked) {
			return consumed, policyError
		}
		if e.excluded || errors.Is(policyError, protection.ErrBlocked) || len(s.params.ExcludedExtensions) > 0 && util.URLFileExcluded(e.request.URI, s.params.ExcludedExtensions) {
			if e.request.Depth < 0 || e.request.Hops < 0 {
				return consumed, fmt.Errorf("negative traversal depth")
			}
			e.excluded = true
			e.parked = false
			consumed++
			completed = append(completed, e)
			continue
		}
		if e.parked {
			completed = append(completed, e)
			consumed++
			continue
		}
		// Existing records may be duplicates or better paths needing no new slot.
		if (available <= 0 || hosts[e.host] <= 0) && admissionEntryNeedsSlot(e, known) {
			deferrals++
			continue
		}
		used, committed := batched[e.key]
		var result error
		if !committed {
			used, result = s.admit(ctx, e.request)
		}
		if result == nil {
			if used {
				known[e.request.URI] = true
				available--
				hosts[e.host]--
			}
			e.noSlot = !used
			consumed++
			completed = append(completed, e)
		} else if errors.Is(result, ErrTrapExcluded) {
			e.parked = true
			completed = append(completed, e)
			consumed++
		} else if errors.Is(result, ErrRejected) {
			e.rejected = true
			completed = append(completed, e)
		} else if errors.Is(result, ErrCapacity) {
			deferrals++
			// Another caller may have filled either limit since our snapshot.
			if err := s.view(func(tx *badger.Txn) error {
				var pending, host int
				if err := read(tx, "meta/pending", &pending); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
				if err := read(tx, "site_pending/"+e.host, &host); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
				available = s.params.MaxPending - pending
				hosts[e.host] = s.params.MaxPendingPerOrigin - host
				return nil
			}); err != nil {
				return consumed, err
			}
		} else {
			return consumed, result
		}
	}
	s.publisherDuration("publisher_discovery_admit", time.Since(admissionStarted))
	admissionMeasured = true
	ackStarted := time.Now()
	err = s.checkpointDiscovery(ctx, completed, cursor, last, deferrals, attempted[:]...)
	s.publisherDuration("publisher_discovery_ack", time.Since(ackStarted))
	if err != nil {
		return consumed, err
	}
	return consumed, nil
}

type discoveryEntry struct {
	capacityKnown bool
	needsSlot     bool
	routeOnly     bool
	noSlot        bool
	stale         bool
	route         string
	routeClass    int
	repeated      bool
	key           string
	request       message.FetcherRequest
	host          string
	rejected      bool
	excluded      bool
	parked        bool
	purgeReceipt  bool
}

// Admission and staging cleanup deliberately remain separate transactions.
// Interrupted cleanup replays through idempotent admission. Each cleanup chunk
// is atomic, including its marker counts; a deleted cursor remains seekable.
func (s *Store) checkpointDiscovery(ctx context.Context, entries []discoveryEntry, previous, last string, deferrals int, attempted ...discoveryEntry) error {
	uris := []string{}
	for n := range entries {
		e := &entries[n]
		if !e.parked {
			continue
		}
		for _, ref := range []*string{&e.request.Origin, &e.request.ScopeRoot} {
			if *ref == "" {
				continue
			}
			err := s.policy.Check(*ref)
			if errors.Is(err, protection.ErrBlocked) {
				*ref = ""
			} else if err != nil {
				return err
			}
		}
		uris = append(uris, e.request.URI)
		if e.request.Origin != "" {
			uris = append(uris, e.request.Origin)
		}
		if e.request.ScopeRoot != "" {
			uris = append(uris, e.request.ScopeRoot)
		}
	}
	if len(uris) == 0 {
		return s.checkpointDiscoveryGuarded(ctx, entries, previous, last, deferrals, attempted...)
	}
	err := s.policy.GuardMany(uris, func() error {
		return s.checkpointDiscoveryGuarded(ctx, entries, previous, last, deferrals, attempted...)
	})
	if errors.Is(err, protection.ErrBlocked) {
		return protection.ErrChanged
	}
	return err
}
func (s *Store) checkpointDiscoveryGuarded(ctx context.Context, entries []discoveryEntry, previous, last string, deferrals int, attempted ...discoveryEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	checkpoint := func(tx *badger.Txn) error {
		return s.checkpointDiscoveryProgress(tx, entries, previous, last, deferrals, attempted...)
	}
	size := 128
	for at := 0; at < len(entries); {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := size
		if n > len(entries)-at {
			n = len(entries) - at
		}
		err := s.update(func(tx *badger.Txn) error {
			skipped := int64(0)
			routing := &repeatedAcks{chunks: map[string]repeatedChunk{}}
			for _, e := range entries[at : at+n] {
				counted, err := s.ackDiscovery(tx, e, routing)
				if err != nil {
					return err
				}
				if counted {
					skipped++
				}
			}
			if err := s.flushRepeatedAcks(tx, routing); err != nil {
				return err
			}
			if skipped > 0 {
				if err := increment(tx, "meta/policy_skips", skipped); err != nil {
					return err
				}
			}
			if at+n == len(entries) {
				return checkpoint(tx)
			}
			return nil
		})
		if errors.Is(err, badger.ErrTxnTooBig) && n > 1 {
			size = n / 2
			continue
		}
		if err != nil {
			return err
		}
		at += n
	}
	if len(entries) > 0 || last == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.update(checkpoint)
}

func (s *Store) ackDiscovery(tx *badger.Txn, e discoveryEntry, caches ...*repeatedAcks) (bool, error) {
	if e.routeOnly {
		return false, nil
	}
	if _, err := tx.Get([]byte(e.key)); err == badger.ErrKeyNotFound {
		return false, s.ackRepeatedChunk(tx, e.key, caches...)
	} else if err != nil {
		return false, err
	}
	if e.parked {
		if err := s.ackRepeatedChunk(tx, e.key, caches...); err != nil {
			return false, err
		}
		key := "trap/staged/" + util.SiteKey(e.request.URI) + "/" + e.key
		if err := write(tx, key, e.request); err != nil {
			return false, err
		}
		if err := tx.Delete([]byte(e.key)); err != nil {
			return false, err
		}
		if err := increment(tx, "meta/trap_parked", 1); err != nil {
			return false, err
		}
		return false, increment(tx, "meta/staged", -1)
	}
	if e.rejected {
		if err := increment(tx, "meta/budget_rejected", 1); err != nil {
			return false, err
		}
	}
	if err := tx.Delete([]byte(e.key)); err != nil {
		return false, err
	}
	if err := s.finishDiscoveryReceipt(tx, e.key, e.purgeReceipt, caches...); err != nil {
		return false, err
	}
	return e.excluded, increment(tx, "meta/staged", -1)
}

func (s *Store) finishDiscoveryReceipt(tx *badger.Txn, key string, deleteEmpty bool, caches ...*repeatedAcks) error {
	if err := s.ackRepeatedChunk(tx, key, caches...); err != nil {
		return err
	}
	parts := strings.Split(key, "/")
	if len(parts) != 3 || parts[0] != "staged" || parts[1] == "" {
		return fmt.Errorf("invalid discovery key")
	}
	index, err := strconv.Atoi(parts[2])
	if err != nil {
		return err
	}
	marker := fmt.Sprintf("discovery/%s/%08d", parts[1], index/128*128)
	var remaining int
	if err := read(tx, marker, &remaining); err != nil {
		return err
	}
	remaining--
	if remaining < 0 {
		return fmt.Errorf("invalid discovery chunk count")
	}
	if remaining == 0 {
		if deleteEmpty {
			return tx.Delete([]byte(marker))
		}
		if err := writeTTL(tx, marker, 0, time.Duration(s.params.Retention.DedupFor)); err != nil {
			return err
		}
	} else if err := write(tx, marker, remaining); err != nil {
		return err
	}
	return nil
}
