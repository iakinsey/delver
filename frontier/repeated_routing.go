package frontier

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
)

type RepeatedRouting struct {
	Format    int    `json:"format"`
	Ready     bool   `json:"ready"`
	Phase     string `json:"phase"`
	Cursor    string `json:"cursor,omitempty"`
	Epoch     int64  `json:"epoch"`
	Target    int64  `json:"target"`
	Completed int64  `json:"completed"`
	Settings  string `json:"settings"`
}
type repeatedChunk struct {
	Normal   [2]uint64 `json:"normal"`
	Repeated [2]uint64 `json:"repeated"`
}

func bitSet(bits *[2]uint64, n int)     { bits[n/64] |= uint64(1) << uint(n%64) }
func bitClear(bits *[2]uint64, n int)   { bits[n/64] &^= uint64(1) << uint(n%64) }
func bitHas(bits [2]uint64, n int) bool { return bits[n/64]&(uint64(1)<<uint(n%64)) != 0 }
func bitAny(bits [2]uint64) bool        { return bits[0] != 0 || bits[1] != 0 }
func (s *Store) initializeRepeated() error {
	s.repeatedEpoch = repeatedSettingsEpoch(s.repeatedSettings())
	var state RepeatedRouting
	if err := s.db.View(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/routing", &state) }); err != nil {
		return err
	}
	if s.repeatedSettings().Mode == "off" && state.Format == 0 {
		return nil
	}
	s.hasRepeated.Store(true)
	var dispatchStep uint64
	if err := s.db.View(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/dispatch_step", &dispatchStep) }); err != nil {
		return err
	}
	s.repeatedScanStep.Store(dispatchStep)
	return s.update(func(tx *badger.Txn) error {
		hash := repeatedDigest(struct {
			Version  int
			Settings repetition.Settings
		}{repetition.ProfileVersion, s.repeatedSettings()})
		changed := state.Format == 0 || state.Settings != hash
		if state.Format == 0 {
			state = RepeatedRouting{Format: 1, Target: 1, Epoch: 1, Phase: "chunks", Settings: hash}
			var pending, staged int64
			if err := repeatedRead(tx, "meta/pending", &pending); err != nil {
				return err
			}
			if err := repeatedRead(tx, "meta/staged", &staged); err != nil {
				return err
			}
			if pending == 0 && staged == 0 {
				state.Ready = true
				state.Phase = ""
				state.Completed = 1
			}
		} else if state.Settings != hash {
			state.Ready = false
			state.Target++
			state.Settings = hash
			if state.Phase == "" {
				state.Phase = "chunks"
				state.Cursor = ""
				state.Epoch = state.Target
			}
		}
		if err := write(tx, "repeated/routing", state); err != nil {
			return err
		}
		if changed {
			return s.enqueueRepeatedProjection(tx, repetition.Update{})
		}
		return nil
	})
}
func (s *Store) markRepeatedRouting(tx *badger.Txn) error {
	var state RepeatedRouting
	if err := repeatedRead(tx, "repeated/routing", &state); err != nil {
		return err
	}
	state.Target++
	if state.Phase == "" {
		state.Phase = "chunks"
		state.Cursor = ""
		state.Epoch = state.Target
	}
	return write(tx, "repeated/routing", state)
}
func chunkIdentity(marker string) (string, int, error) {
	parts := strings.Split(marker, "/")
	if len(parts) != 3 || parts[0] != "discovery" {
		return "", 0, fmt.Errorf("invalid discovery receipt")
	}
	n, e := strconv.Atoi(parts[2])
	return parts[1], n, e
}
func chunkMarker(key string) (string, int, error) {
	parts := strings.Split(key, "/")
	if len(parts) != 3 || parts[0] != "staged" {
		return "", 0, fmt.Errorf("invalid staged identity")
	}
	n, e := strconv.Atoi(parts[2])
	return fmt.Sprintf("discovery/%s/%08d", parts[1], n/128*128), n % 128, e
}
func chunkSuffix(marker string) string { return strings.TrimPrefix(marker, "discovery/") }
func (s *Store) writeChunkRouting(tx *badger.Txn, marker string, c repeatedChunk) error {
	suffix := chunkSuffix(marker)
	for class, bits := range [][2]uint64{c.Normal, c.Repeated} {
		key := fmt.Sprintf("repeated/ready/%d/%s", class, suffix)
		if bitAny(bits) {
			if e := tx.Set([]byte(key), nil); e != nil {
				return e
			}
		} else if _, err := tx.Get([]byte(key)); err == nil {
			if err := tx.Delete([]byte(key)); err != nil {
				return err
			}
		} else if err != badger.ErrKeyNotFound {
			return err
		}
	}
	key := "repeated/chunk/" + suffix
	if !bitAny(c.Normal) && !bitAny(c.Repeated) {
		return tx.Delete([]byte(key))
	}
	return write(tx, key, c)
}
func (s *Store) routeRepeatedChunk(tx *badger.Txn, marker string, caches ...*repeatedClassifier) error {
	var cache *repeatedClassifier
	if len(caches) > 0 {
		cache = caches[0]
	} else {
		cache = newRepeatedClassifier(s, tx)
	}
	digest, start, e := chunkIdentity(marker)
	if e != nil {
		return e
	}
	var remaining int
	if e := repeatedRead(tx, marker, &remaining); e != nil {
		return e
	}
	c := repeatedChunk{}
	if remaining > 0 {
		for i := 0; i < 128; i++ {
			key := fmt.Sprintf("staged/%s/%08d", digest, start+i)
			var entry discoveryEntry
			if e := read(tx, key, &entry.request); e == badger.ErrKeyNotFound {
				continue
			} else if e != nil {
				return e
			}
			r := Candidate{Request: entry.request}
			repeated, e := s.candidateRepeated(tx, r, cache)
			if e != nil {
				return e
			}
			if repeated {
				bitSet(&c.Repeated, i)
			} else {
				bitSet(&c.Normal, i)
			}
		}
	}
	return s.writeChunkRouting(tx, marker, c)
}
func (s *Store) ackRepeatedChunk(tx *badger.Txn, key string, caches ...*repeatedAcks) error {
	if !s.hasRepeated.Load() {
		return nil
	}
	marker, bit, e := chunkMarker(key)
	if e != nil {
		return e
	}
	var c repeatedChunk
	known := false
	if len(caches) > 0 {
		c, known = caches[0].chunks[marker]
	}
	if !known {
		if e := repeatedRead(tx, "repeated/chunk/"+chunkSuffix(marker), &c); e != nil {
			return e
		}
	}
	bitClear(&c.Normal, bit)
	bitClear(&c.Repeated, bit)
	if len(caches) > 0 {
		caches[0].chunks[marker] = c
		return nil
	}
	return s.writeChunkRouting(tx, marker, c)
}

// MaintainRepeatedRouting never blocks startup. Each transaction updates at
// most 24 receipt chunks (under 128 metadata mutations), or 128 pending rows.
// Payload keys, original receipts, sequences and seek identities are retained.
func (s *Store) MaintainRepeatedRouting(ctx context.Context, limit int) error {
	if !s.hasRepeated.Load() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Completed routing needs no writer ownership or synchronous transaction.
	var pending RepeatedRouting
	if err := s.boundedReadView(func(tx *badger.Txn) error { return read(tx, "repeated/routing", &pending) }); err != nil {
		return err
	}
	if pending.Phase == "" {
		return nil
	}
	limit = min(128, max(1, limit))
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(func(tx *badger.Txn) error {
		cache := newRepeatedClassifier(s, tx)
		var state RepeatedRouting
		if e := read(tx, "repeated/routing", &state); e != nil {
			return e
		}
		if state.Phase == "" {
			return nil
		}
		prefix := "discovery/"
		budget := 1
		if state.Phase == "pending" {
			prefix = "p/"
			if s.repeatedSettings().Mode == "off" {
				var e error
				prefix, e = primaryPrefix(tx)
				if e != nil {
					return e
				}
			}
			budget = limit
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.AllVersions = true
		opts.Prefix = []byte(prefix)
		it := tx.NewIterator(opts)
		defer it.Close()
		start := prefix
		cursor, e := primarySeek(prefix, state.Cursor)
		if e != nil {
			return e
		}
		if cursor != "" {
			start = cursor + "\x00"
		}
		n := 0
		for it.Seek([]byte(start)); it.ValidForPrefix([]byte(prefix)) && n < budget; nextPhysicalKey(it, string(it.Item().Key())) {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := string(it.Item().Key())
			state.Cursor = primaryCursor(prefix, key)
			n++
			if it.Item().IsDeletedOrExpired() {
				continue
			}
			if state.Phase == "chunks" {
				if e := s.routeRepeatedChunk(tx, key, cache); e != nil {
					return e
				}
			} else {
				uri := strings.TrimPrefix(key, "u/")
				if prefix == "mc/url/" {
					var current Candidate
					if e := read(tx, key, &current); e != nil {
						return e
					}
					uri = current.Request.URI
				}
				if prefix == "p/" {
					if e := read(tx, key, &uri); e != nil {
						return e
					}
				}
				var c Candidate
				if e := s.readCandidate(tx, uri, &c); e == badger.ErrKeyNotFound {
					continue
				} else if e != nil {
					return e
				}
				pinSeed := c.Request.Origin == "" && !c.NormalPinned
				if pinSeed {
					c.NormalPinned = true
				}
				repeated, e := s.candidateRepeated(tx, c, cache)
				if e != nil {
					return e
				}
				if c.Repeated != repeated || pinSeed {
					if e := s.schedule(tx, c, true); e != nil {
						return e
					}
					c.Repeated = repeated
					if e := s.writeCandidate(tx, c); e != nil {
						return e
					}
					if c.State == "pending" || c.State == "reserved" {
						if e := s.schedule(tx, c, false); e != nil {
							return e
						}
					}
				}
			}
		}
		if !it.ValidForPrefix([]byte(prefix)) {
			state.Cursor = ""
			if state.Phase == "chunks" {
				state.Phase = "pending"
			} else {
				state.Ready = true
				state.Completed = state.Epoch
				state.Phase = ""
				if state.Target > state.Completed {
					state.Phase = "chunks"
					state.Epoch = state.Target
				}
			}
		}
		return write(tx, "repeated/routing", state)
	})
}
func (s *Store) RepeatedAdmissionShare() int {
	if s.repeatedSettings().Mode != "deprioritize" {
		return 0
	}
	return s.repeatedSettings().AdmissionShare
}
func repeatedTurn(step uint64, share int) bool { return repetition.Turn(step, share) }

// Routed discovery readers seek receipt chunks in each class. They never
// materialize the staging backlog or create a URL-level deduplication index.
func (s *Store) repeatedDiscoveryWindow(tx *badger.Txn, limit int) ([]discoveryEntry, bool, error) {
	var state RepeatedRouting
	if e := repeatedRead(tx, "repeated/routing", &state); e != nil {
		return nil, false, e
	}
	if !state.Ready || s.repeatedSettings().Mode != "deprioritize" {
		return nil, false, nil
	}
	readers := [2]*repeatedDiscoveryReader{}
	for class := range readers {
		prefix := fmt.Sprintf("repeated/ready/%d/", class)
		var cursor string
		if e := repeatedRead(tx, fmt.Sprintf("repeated/stage_cursor/%d", class), &cursor); e != nil {
			return nil, false, e
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.AllVersions = true
		opts.Prefix = []byte(prefix)
		r := &repeatedDiscoveryReader{tx: tx, it: tx.NewIterator(opts), prefix: prefix, class: class, limit: limit, cursorKey: cursor, cursorBit: -1}
		defer r.it.Close()
		if parts := strings.Split(cursor, "|"); len(parts) == 2 {
			r.cursorKey = parts[0]
			r.cursorBit, _ = strconv.Atoi(parts[1])
		}
		start := prefix
		if r.cursorKey != "" {
			start = r.cursorKey
		}
		r.it.Seek([]byte(start))
		readers[class] = r
	}
	var step uint64
	if e := repeatedRead(tx, "repeated/stage_step", &step); e != nil {
		return nil, false, e
	}
	var deferred uint64
	if e := repeatedRead(tx, "repeated/stage_deferral_step", &deferred); e != nil {
		return nil, false, e
	}
	step += deferred
	out := make([]discoveryEntry, 0, limit)
	for len(out) < limit {
		class := 0
		if repeatedTurn(step, s.repeatedSettings().AdmissionShare) {
			class = 1
		}
		entry, ok, err := readers[class].next()
		if err != nil {
			return nil, false, err
		}
		if !ok {
			entry, ok, err = readers[1-class].next()
			if err != nil {
				return nil, false, err
			}
		}
		if !ok {
			break
		}
		out = append(out, entry)
		step++
	}
	return out, true, nil
}

// Each class advances only when selected, borrowing from the other when empty.
// Keep the old per-class chunk budget and cursor/wrap rules, but decode only
// payloads that enter the returned window rather than two complete windows.
// All iterator/chunk state belongs to this read transaction, never a cache
// that could outlive a purge or routing update.
type repeatedDiscoveryReader struct {
	tx                         *badger.Txn
	it                         *badger.Iterator
	prefix, cursorKey          string
	class, limit, cursorBit    int
	chunks, bit, first         int
	key, digest                string
	bits                       [2]uint64
	loaded, wrapped, exhausted bool
}

func (r *repeatedDiscoveryReader) next() (discoveryEntry, bool, error) {
	lastDeleted := ""
	for !r.exhausted {
		if r.loaded {
			for r.bit < 128 {
				i := r.bit
				r.bit++
				if r.key == r.cursorKey && ((!r.wrapped && i <= r.cursorBit) || (r.wrapped && i > r.cursorBit)) || !bitHas(r.bits, i) {
					continue
				}
				key := fmt.Sprintf("staged/%s/%08d", r.digest, r.first+i)
				entry := discoveryEntry{key: key, route: fmt.Sprintf("%s|%03d", r.key, i), routeClass: r.class, repeated: r.class == 1}
				if err := read(r.tx, key, &entry.request); err == badger.ErrKeyNotFound {
					entry.stale = true
				} else if err != nil {
					return discoveryEntry{}, false, err
				}
				return entry, true, nil
			}
			nextPhysicalKey(r.it, r.key)
			r.loaded = false
		}
		if r.chunks >= r.limit {
			break
		}
		if !r.it.ValidForPrefix([]byte(r.prefix)) || r.wrapped && r.cursorKey != "" && string(r.it.Item().Key()) > r.cursorKey {
			if r.wrapped || r.cursorKey == "" {
				break
			}
			r.it.Seek([]byte(r.prefix))
			r.wrapped = true
			continue
		}
		r.chunks++
		r.key = string(r.it.Item().Key())
		if r.it.Item().IsDeletedOrExpired() {
			key := r.key
			nextPhysicalKey(r.it, key)
			if key == r.cursorKey && r.cursorBit == 127 && !r.wrapped {
				continue
			}
			// A tombstone has no payload or receipt obligation. Persist its seek
			// position so the next bounded pass does not revisit this deleted range.
			lastDeleted = key
			continue
		}
		suffix := strings.TrimPrefix(r.key, r.prefix)
		var err error
		r.digest, r.first, err = chunkIdentity("discovery/" + suffix)
		if err != nil {
			return discoveryEntry{}, false, err
		}
		var chunk repeatedChunk
		if err := repeatedRead(r.tx, "repeated/chunk/"+suffix, &chunk); err != nil {
			return discoveryEntry{}, false, err
		}
		r.bits = chunk.Normal
		if r.class == 1 {
			r.bits = chunk.Repeated
		}
		r.loaded, r.bit = true, 0
	}
	r.exhausted = true
	if lastDeleted != "" {
		return discoveryEntry{stale: true, routeOnly: true, route: fmt.Sprintf("%s|127", lastDeleted), routeClass: r.class}, true, nil
	}
	return discoveryEntry{}, false, nil
}

func (s *Store) checkpointRepeatedRoute(tx *badger.Txn, e discoveryEntry) error {
	if e.route == "" {
		return nil
	}
	return write(tx, fmt.Sprintf("repeated/stage_cursor/%d", e.routeClass), e.route)
}

// Normal provenance is independent of traversal-path improvements.
func (s *Store) updateRepeatedCandidate(tx *badger.Txn, c *Candidate, rOrigin string, caches ...*repeatedClassifier) error {
	if !s.hasRepeated.Load() {
		return nil
	}
	old := *c
	var cache *repeatedClassifier
	if len(caches) > 0 {
		cache = caches[0]
	} else {
		cache = newRepeatedClassifier(s, tx)
	}
	if err := s.mergeRepeatedOrigins(c, rOrigin, cache); err != nil {
		return err
	}
	repeated := c.Repeated
	if c.Terminal == 0 {
		var e error
		repeated, e = s.candidateRepeated(tx, *c, cache)
		if e != nil {
			return e
		}
	}
	c.Repeated = repeated
	if c.State == "pending" && old.Repeated != repeated {
		if e := s.schedule(tx, old, true); e != nil {
			return e
		}
		if e := s.schedule(tx, *c, false); e != nil {
			return e
		}
	}
	if old.Repeated != c.Repeated || old.NormalPinned != c.NormalPinned || len(old.Origins) != len(c.Origins) {
		return s.writeCandidate(tx, *c)
	}
	return nil
}

// Receipt bits are coalesced only inside the already-bounded cleanup commit.
// The payload deletions, counters, original receipts and routing masks remain
// atomic; synchronous ownership acknowledgments still wait for that commit.
type repeatedAcks struct{ chunks map[string]repeatedChunk }

func (s *Store) flushRepeatedAcks(tx *badger.Txn, cache *repeatedAcks) error {
	for marker, c := range cache.chunks {
		if err := s.writeChunkRouting(tx, marker, c); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) RepeatedDispatchStep() (uint64, error) {
	var step uint64
	view := s.view
	if s.originCatalogSelected.Load() || s.evidenceOwnerEnabled.Load() {
		view = s.selectionView
	}
	err := view(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/dispatch_step", &step) })
	return step, err
}
