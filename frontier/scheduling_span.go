package frontier

import (
	"context"
	"github.com/dgraph-io/badger/v3"
	"strings"
	"sync"
	"time"
)

// Five conservative in-memory spans avoid walking historical keys outside the
// live endpoints of the existing host/retry indexes. They add no durable index.
var spanPrefixes = [...]string{"hs/", "fhs/", "rhs/", "frhs/", "retry_ready/"}

type schedulingSpan struct{ first, last string }
type schedulingSpanCache struct {
	sync.RWMutex
	generation, readTs uint64
	ready, rebuilding  bool
	spans, delta       [5]schedulingSpan
}

// Truncation rounds outward, preserving ordering while bounding retained key
// storage even for unusually long URLs. The upper byte prefix is conservative.
func boundedSchedulingKey(key string) schedulingSpan {
	if len(key) <= 4096 {
		return schedulingSpan{key, key}
	}
	first := strings.Clone(key[:4096])
	upper := []byte(first)
	for i := len(upper) - 1; i >= 0; i-- {
		if upper[i] != 255 {
			upper[i]++
			return schedulingSpan{first, string(upper[:i+1])}
		}
	}
	panic("scheduling key lacks a namespace")
}

func mergeSchedulingSpan(a, b schedulingSpan) schedulingSpan {
	if b.first != "" && (a.first == "" || b.first < a.first) {
		a.first = b.first
	}
	if b.last > a.last {
		a.last = b.last
	}
	return a
}
func (s *Store) noteSchedulingKey(key string) {
	group, _, _ := strings.Cut(key, "/")
	for i, prefix := range spanPrefixes {
		if group+"/" != prefix {
			continue
		}
		s.indexSpans.Lock()
		s.indexSpans.spans[i] = mergeSchedulingSpan(s.indexSpans.spans[i], boundedSchedulingKey(key))
		if s.indexSpans.rebuilding {
			s.indexSpans.delta[i] = mergeSchedulingSpan(s.indexSpans.delta[i], boundedSchedulingKey(key))
		}
		s.indexSpans.Unlock()
		return
	}
}
func (s *Store) invalidateSchedulingSpans() {
	s.indexSpans.Lock()
	s.indexSpans.generation++
	s.indexSpans.ready = false
	s.indexSpans.rebuilding = false
	s.indexSpans.spans = [5]schedulingSpan{}
	s.indexSpans.delta = [5]schedulingSpan{}
	s.indexSpans.Unlock()
}
func (s *Store) schedulingSpan(tx *badger.Txn, prefix string) (schedulingSpan, bool) {
	s.indexSpans.RLock()
	defer s.indexSpans.RUnlock()
	if !s.indexSpans.ready || tx.ReadTs() < s.indexSpans.readTs {
		return schedulingSpan{}, false
	}
	for i, p := range spanPrefixes {
		if p == prefix {
			return s.indexSpans.spans[i], true
		}
	}
	return schedulingSpan{}, false
}
func (s *Store) rebuildSchedulingSpans(ctx context.Context) error {
	started := time.Now()
	defer func() { s.publisherDuration("publisher_index_span_rebuild", time.Since(started)) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Join the writer only to establish the snapshot and capture subsequent
	// insertions. Endpoint lookup happens outside the publication writer lock.
	s.mu.Lock()
	tx := s.db.NewTransaction(false)
	s.indexSpans.Lock()
	s.indexSpans.generation++
	generation := s.indexSpans.generation
	// Keep the previous conservative spans usable during a periodic refresh.
	s.indexSpans.rebuilding = true
	s.indexSpans.delta = [5]schedulingSpan{}
	s.indexSpans.Unlock()
	s.mu.Unlock()
	defer tx.Discard()
	defer func() {
		s.indexSpans.Lock()
		if s.indexSpans.generation == generation && s.indexSpans.rebuilding {
			s.indexSpans.rebuilding = false
			s.indexSpans.delta = [5]schedulingSpan{}
		}
		s.indexSpans.Unlock()
	}()
	spans := [5]schedulingSpan{}
	for i, prefix := range spanPrefixes {
		for _, reverse := range []bool{false, true} {
			if err := ctx.Err(); err != nil {
				return err
			}
			opts := badger.DefaultIteratorOptions
			opts.Prefix = []byte(prefix)
			opts.PrefetchValues = false
			opts.Reverse = reverse
			it := tx.NewIterator(opts)
			start := prefix
			if reverse {
				start += "\xff"
			}
			it.Seek([]byte(start))
			if it.ValidForPrefix([]byte(prefix)) {
				key := string(it.Item().KeyCopy(nil))
				bound := boundedSchedulingKey(key)
				if reverse {
					spans[i].last = bound.last
				} else {
					spans[i].first = bound.first
				}
			}
			it.Close()
		}
	}
	s.indexSpans.Lock()
	defer s.indexSpans.Unlock()
	if s.indexSpans.generation != generation {
		return nil
	}
	for i, span := range spans {
		s.indexSpans.spans[i] = mergeSchedulingSpan(span, s.indexSpans.delta[i])
	}
	s.indexSpans.readTs = tx.ReadTs()
	s.indexSpans.ready = true
	s.indexSpans.rebuilding = false
	s.indexSpans.delta = [5]schedulingSpan{}
	return nil
}
