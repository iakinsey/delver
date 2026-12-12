package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
	"strings"
	"time"
)

type TrapMeasurement = trap.Measurement
type TrapFamily = trap.Family
type TrapDecision = trap.Decision

func (s *Store) ObserveTrap(ctx context.Context, o trap.Observation) (bool, error) {
	p := s.params.Traps
	if p == nil || !p.Enabled || len(o.Signature) != 64 || o.Tokens < 5 {
		return false, nil
	}
	var blocked bool
	err := s.policy.GuardMany([]string{o.URI, site.HTTPURL(o.Site)}, func() error {
		// Register the write before inspecting references. A concurrent policy
		// activation joins this write before its purge; later observations filter
		// already-blocked destinations without dropping the allowed source page.
		kept := make([]string, 0, len(o.Destinations))
		for _, destination := range o.Destinations {
			if e := s.policy.Check(site.HTTPURL(destination)); e != nil {
				if e == protection.ErrBlocked {
					continue
				}
				return e
			}
			kept = append(kept, destination)
		}
		o.Destinations = kept
		var e error
		blocked, e = s.observeTrap(ctx, o)
		return e
	})
	if err == nil && s.evidenceOwnerEnabled.Load() {
		s.refreshOriginReadView()
	}
	return blocked, err
}

// Scoring needs only identity and structure. Decode evidence only for the winner;
// a single candidate keeps the original one-read path. All reads share the transaction.
func closestTrapFamily(tx *badger.Txn, candidates map[string]bool, signature []uint64, minimum float64) (TrapFamily, float64, error) {
	return (EvidenceAnalyzer{}).ClosestTrapFamily(&badgerEvidenceTransaction{tx: tx}, candidates, signature, minimum)
}

func (s *Store) observeTrap(ctx context.Context, o trap.Observation) (bool, error) {
	p := s.params.Traps
	if p == nil || !p.Enabled || len(o.Signature) != 64 || o.Tokens < 5 {
		return false, nil
	}
	if e := ctx.Err(); e != nil {
		return false, e
	}
	// Serialize observations, but leave family decoding and scoring outside the
	// publication writer lock. Commit still joins the authoritative writer path;
	// concurrent restoration or purge invalidates this snapshot and is retried.
	s.trapMu.Lock()
	defer s.trapMu.Unlock()
	blocked, changed := false, false

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		started := time.Now()
		blocked, changed = false, false
		tx := s.db.NewTransaction(true)
		err := s.prepareTrapMutation(tx, o, &blocked, &changed)
		if err == nil && changed {
			s.mu.Lock()
			err = ctx.Err()
			if err == nil {
				err = tx.Commit()
			}
			s.mu.Unlock()
		}
		tx.Discard()
		s.measure(started, err)
		if err == badger.ErrConflict {
			continue
		}
		return blocked, err
	}
}
func (s *Store) TrapDecisions(ctx context.Context) ([]TrapDecision, error) {
	out := []TrapDecision{}
	e := s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("trap/blocked/")); it.ValidForPrefix([]byte("trap/blocked/")); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			var d TrapDecision
			if e := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &d) }); e != nil {
				return e
			}
			if d.Reason == gatewayReason {
				var cluster GatewayCluster
				if err := read(tx, "trap/gateway/"+d.Family, &cluster); err == nil {
					d.Sites = cluster.Members
					d.Gateway = &cluster
				} else if err != badger.ErrKeyNotFound {
					return err
				}
			}
			out = append(out, d)
		}
		return nil
	})
	return out, e
}

// prepareTrapMutation scores and stages evidence in the caller's transaction.
// Its caller keeps expensive preparation outside publication writer ownership.
func (s *Store) prepareTrapMutation(tx *badger.Txn, o trap.Observation, blocked, changed *bool, caches ...*structureLookupCache) error {
	return s.evidenceAnalyzer().PrepareTrap(s.detectorTransaction(tx, caches...), o, blocked, changed)
}

func (s *Store) trapBlocked(tx *badger.Txn, raw string) bool {
	if _, e := tx.Get([]byte("trap/allow/" + site.Key(raw))); e == nil {
		return false
	}
	_, e := tx.Get([]byte("trap/blocked/" + site.Key(raw)))
	return e == nil
}

func (s *Store) ParkTraps(ctx context.Context, cs []Candidate) error {
	if len(cs) == 0 {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, candidate := range cs {
		if e := ctx.Err(); e != nil {
			return e
		}
		if e := s.update(func(tx *badger.Txn) error { return s.parkTrapTx(tx, candidate) }); e != nil {
			return e
		}
	}
	return nil
}

// Native selection collects bounded parking work while still reaching ready
// sites. Commit its state changes together; never pay one sync per excluded URL.
func (s *Store) ParkOriginTraps(ctx context.Context, cs []Candidate) error {
	if !s.originCatalogSelected.Load() {
		return s.ParkTraps(ctx, cs)
	}
	for start := 0; start < len(cs); start += 128 {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		err := s.parkOriginTrapBatch(ctx, cs[start:min(start+128, len(cs))])
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *Store) parkOriginTrapBatch(ctx context.Context, cs []Candidate) error {
	err := s.update(func(tx *badger.Txn) error {
		for _, c := range cs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.parkTrapTx(tx, c); err != nil {
				return err
			}
		}
		return nil
	})
	if err == badger.ErrTxnTooBig && len(cs) > 1 {
		half := len(cs) / 2
		if err := s.parkOriginTrapBatch(ctx, cs[:half]); err != nil {
			return err
		}
		return s.parkOriginTrapBatch(ctx, cs[half:])
	}
	return err
}

func (s *Store) parkTrapTx(tx *badger.Txn, candidate Candidate) error {
	var c Candidate
	if e := s.readCandidate(tx, candidate.Request.URI, &c); e == badger.ErrKeyNotFound {
		return nil
	} else if e != nil {
		return e
	}
	if (c.State != "pending" && c.State != "reserved") || !s.trapBlocked(tx, c.Request.URI) {
		return nil
	}
	if c.State == "reserved" {
		if e := tx.Delete([]byte(fmt.Sprintf("reserved/%020d/%s", c.Sequence, c.Request.URI))); e != nil {
			return e
		}
		if e := increment(tx, "meta/reserved", -1); e != nil {
			return e
		}
	}
	if e := s.schedule(tx, c, true); e != nil {
		return e
	}
	if e := tx.Delete([]byte(index(c))); e != nil {
		return e
	}
	if e := increment(tx, "meta/pending", -1); e != nil {
		return e
	}
	if e := increment(tx, "site_pending/"+site.Key(c.Request.Host), -1); e != nil {
		return e
	}
	if e := increment(tx, "meta/trap_parked", 1); e != nil {
		return e
	}
	c.State = "trap_parked"
	if e := s.writeCandidate(tx, c); e != nil {
		return e
	}
	return write(tx, fmt.Sprintf("trap/parked/%s/%020d/%s", site.Key(c.Request.Host), c.Sequence, c.Request.URI), c.Request.URI)
}
func (s *Store) RestoreTrap(ctx context.Context, key string) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	key = site.Key(key)
	if key == "" {
		return fmt.Errorf("site required")
	}
	return s.policy.Guard(site.HTTPURL(key), func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.update(func(tx *badger.Txn) error {
			if _, e := tx.Get([]byte("trap/allow/" + key)); e == nil {
				return nil
			}
			if _, e := tx.Get([]byte("trap/blocked/" + key)); e != nil {
				if e == badger.ErrKeyNotFound {
					return fmt.Errorf("trap exclusion not found")
				}
				return e
			}
			if e := tx.Delete([]byte("trap/blocked/" + key)); e != nil {
				return e
			}
			if e := write(tx, "meta/park_cursor", "trap/parked/"+key+"/"); e != nil {
				return e
			}
			if e := write(tx, "meta/parked_staged_cursor", "trap/staged/"+key+"/"); e != nil {
				return e
			}
			return write(tx, "trap/allow/"+key, true)
		})
	})
}

func (s *Store) DrainParked(ctx context.Context, limit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if limit < 1 {
		return fmt.Errorf("parked scan limit must be positive")
	}
	if s.originCatalogSelected.Load() {
		empty := false
		if err := s.boundedReadView(func(tx *badger.Txn) error {
			var count int64
			if err := read(tx, "meta/trap_parked", &count); err == nil {
				if count < 0 {
					return fmt.Errorf("invalid parked work count")
				}
				empty = count == 0
				return nil
			} else if err != badger.ErrKeyNotFound {
				return err
			}
			// Legacy stores without a counter must not lose old work. Peek
			// physical keys instead of silently scanning deleted histories.
			empty = true
			for _, prefix := range []string{"trap/parked/", "trap/staged/"} {
				opts := badger.DefaultIteratorOptions
				opts.Prefix, opts.AllVersions, opts.PrefetchValues = []byte(prefix), true, false
				it := tx.NewIterator(opts)
				it.Seek(opts.Prefix)
				have := it.ValidForPrefix(opts.Prefix)
				it.Close()
				if have {
					empty = false
					break
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if empty {
			return nil
		}
	}
	if err := s.drainParkedDiscoveries(ctx, limit); err != nil {
		return err
	}
	if limit < 1 {
		return fmt.Errorf("parked scan limit must be positive")
	}
	type row struct{ key, uri string }
	rows := []row{}
	cursor := ""
	last := ""
	inspected := 0
	if e := s.boundedReadView(func(tx *badger.Txn) error {
		if e := read(tx, "meta/park_cursor", &cursor); e != nil && e != badger.ErrKeyNotFound {
			return e
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.AllVersions = true
		opts.Prefix = []byte("trap/parked/")
		it := tx.NewIterator(opts)
		defer it.Close()
		scan := func(start, stop string) error {
			for it.Seek([]byte(start)); it.ValidForPrefix([]byte("trap/parked/")) && inspected < limit; nextPhysicalKey(it, string(it.Item().Key())) {
				key := string(it.Item().Key())
				if stop != "" && key >= stop {
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				last = key
				inspected++
				if it.Item().IsDeletedOrExpired() {
					continue
				}
				var uri string
				if e := read(tx, key, &uri); e != nil {
					return e
				}
				if !s.trapBlocked(tx, uri) {
					rows = append(rows, row{key, uri})
				}
			}
			return nil
		}
		if cursor != "" {
			if e := scan(cursor+"\x00", ""); e != nil {
				return e
			}
		}
		if inspected < limit {
			stop := ""
			if cursor != "" {
				stop = cursor + "\x00"
			}
			return scan("trap/parked/", stop)
		}
		return nil
	}); e != nil {
		return e
	}
	if last != "" && last != cursor {
		s.mu.Lock()
		e := s.update(func(tx *badger.Txn) error {
			var current string
			if e := read(tx, "meta/park_cursor", &current); e != nil && e != badger.ErrKeyNotFound {
				return e
			}
			if current == cursor {
				return write(tx, "meta/park_cursor", last)
			}
			return nil
		})
		s.mu.Unlock()
		if e != nil {
			return e
		}
	}
	for _, r := range rows {
		if e := ctx.Err(); e != nil {
			return e
		}
		s.mu.Lock()
		e := s.update(func(tx *badger.Txn) error {
			var c Candidate
			if e := s.readCandidate(tx, r.uri, &c); e == badger.ErrKeyNotFound {
				return tx.Delete([]byte(r.key))
			} else if e != nil {
				return e
			}
			var pending, local int
			if e := read(tx, "meta/pending", &pending); e != nil && e != badger.ErrKeyNotFound {
				return e
			}
			siteKey := site.Key(c.Request.Host)
			if e := read(tx, "site_pending/"+siteKey, &local); e != nil && e != badger.ErrKeyNotFound {
				return e
			}
			if pending >= s.params.MaxPending || local >= s.params.MaxPendingPerOrigin {
				return ErrCapacity
			}
			if e := increment(tx, "meta/trap_parked", -1); e != nil {
				return e
			}
			c.State = "pending"
			if e := s.writeCandidate(tx, c); e != nil {
				return e
			}
			if e := s.schedule(tx, c, false); e != nil {
				return e
			}
			if e := write(tx, index(c), r.uri); e != nil {
				return e
			}
			if e := increment(tx, "meta/pending", 1); e != nil {
				return e
			}
			if e := increment(tx, "site_pending/"+siteKey, 1); e != nil {
				return e
			}
			return tx.Delete([]byte(r.key))
		})
		s.mu.Unlock()
		if e == ErrCapacity {
			continue
		}
		if e != nil {
			return e
		}
	}
	return nil
}

// Excluded discoveries retain their original receipts outside runnable staging.
func (s *Store) drainParkedDiscoveries(ctx context.Context, limit int) error {
	if limit < 1 {
		return fmt.Errorf("parked scan limit must be positive")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.originCatalogSelected.Load() {
		present := false
		if err := s.boundedReadView(func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.Prefix, opts.AllVersions, opts.PrefetchValues = []byte("trap/staged/"), true, false
			it := tx.NewIterator(opts)
			defer it.Close()
			it.Seek(opts.Prefix)
			present = it.ValidForPrefix(opts.Prefix)
			return nil
		}); err != nil {
			return err
		}
		if !present {
			return nil
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateBoundedParkedDiscoveries(ctx, limit)
}
func (s *Store) updateBoundedParkedDiscoveries(ctx context.Context, limit int) error {
	_, err := s.updateBounded(limit, func(tx *badger.Txn, n int) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		cursor, last := "", ""
		if err := read(tx, "meta/parked_staged_cursor", &cursor); err != nil && err != badger.ErrKeyNotFound {
			return 0, err
		}
		inspected := 0
		options := badger.DefaultIteratorOptions
		options.PrefetchValues = false
		options.AllVersions = true
		options.Prefix = []byte("trap/staged/")
		it := tx.NewIterator(options)
		defer it.Close()
		scan := func(start, stop string) error {
			for it.Seek([]byte(start)); it.ValidForPrefix([]byte("trap/staged/")) && inspected < n; nextPhysicalKey(it, string(it.Item().Key())) {
				key := string(it.Item().Key())
				if stop != "" && key >= stop {
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				last = key
				inspected++
				if it.Item().IsDeletedOrExpired() {
					continue
				}
				var request message.FetcherRequest
				if err := read(tx, key, &request); err != nil {
					return err
				}
				if s.trapBlocked(tx, request.URI) {
					continue
				}
				if err := s.policy.Check(request.URI); err == protection.ErrBlocked {
					continue
				} else if err != nil {
					return err
				}
				clearProtectedRequestReferences(&request, func(uri string) bool {
					return s.policy.Check(uri) == protection.ErrBlocked
				})
				original, err := parkedDiscoveryKey(key)
				if err != nil {
					return err
				}
				if err = write(tx, original, request); err != nil {
					return err
				}
				if s.hasRepeated.Load() {
					marker, _, e := chunkMarker(original)
					if e != nil {
						return e
					}
					if e = s.routeRepeatedChunk(tx, marker); e != nil {
						return e
					}
				}
				if err = tx.Delete([]byte(key)); err != nil {
					return err
				}
				if err = increment(tx, "meta/staged", 1); err != nil {
					return err
				}
				if err = increment(tx, "meta/trap_parked", -1); err != nil {
					return err
				}
			}
			return nil
		}
		if cursor != "" {
			if err := scan(cursor+"\x00", ""); err != nil {
				return 0, err
			}
		}
		if inspected < n {
			stop := ""
			if cursor != "" {
				stop = cursor + "\x00"
			}
			if err := scan("trap/staged/", stop); err != nil {
				return 0, err
			}
		}
		if last != "" && last != cursor {
			if err := write(tx, "meta/parked_staged_cursor", last); err != nil {
				return 0, err
			}
		}
		return inspected, nil
	})
	return err
}
func parkedDiscoveryKey(key string) (string, error) {
	parts := strings.SplitN(key, "/", 4)
	if len(parts) != 4 || !strings.HasPrefix(parts[3], "staged/") {
		return "", fmt.Errorf("invalid parked discovery key")
	}
	return parts[3], nil
}
