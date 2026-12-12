package originfrontier

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

type spineReadCounts struct{ count, missing, failed, elapsed, maximum, over100, over250 atomic.Int64 }
type spineReadDetails struct{ prefix [256]spineReadCounts }

// Instrument the existing pinned point lookup. Only a one-byte namespace tag
// survives; no keys, URLs, values or page content enter the metrics.
func (v *spineReadView) Get(key []byte) ([]byte, io.Closer, error) {
	if v.details == nil {
		return v.snapshot.Get(key)
	}
	return v.details.get(v.snapshot, key)
}

type spinePointReader interface {
	Get([]byte) ([]byte, io.Closer, error)
}

func (s *SpineStore) readGet(key []byte) ([]byte, io.Closer, error) {
	return s.readDetails.get(s.db, key)
}
func (d *spineReadDetails) get(reader spinePointReader, key []byte) ([]byte, io.Closer, error) {
	at := time.Now()
	raw, closer, err := reader.Get(key)
	tag := byte(0)
	if len(key) > 0 {
		tag = key[0]
	}
	s := &d.prefix[tag]
	s.observe(time.Since(at), err)
	return raw, closer, err
}

func (s *spineReadCounts) observe(duration time.Duration, err error) {
	elapsed := duration.Nanoseconds()
	s.count.Add(1)
	s.elapsed.Add(elapsed)
	if errors.Is(err, pebble.ErrNotFound) {
		s.missing.Add(1)
	} else if err != nil {
		s.failed.Add(1)
	}
	if elapsed > int64(100*time.Millisecond) {
		s.over100.Add(1)
	}
	if elapsed > int64(250*time.Millisecond) {
		s.over250.Add(1)
	}
	for old := s.maximum.Load(); elapsed > old; old = s.maximum.Load() {
		if s.maximum.CompareAndSwap(old, elapsed) {
			break
		}
	}
}
func (d *spineReadDetails) addMetrics(out map[string]int64) {
	for tag := range d.prefix {
		s := &d.prefix[tag]
		n := s.count.Load()
		if n == 0 {
			continue
		}
		p := fmt.Sprintf("native_read_%02x_", tag)
		s.addMetrics(out, p)
	}
}

func (s *spineReadCounts) addMetrics(out map[string]int64, prefix string) {
	out[prefix+"count"] += s.count.Load()
	out[prefix+"missing"] += s.missing.Load()
	out[prefix+"failed"] += s.failed.Load()
	out[prefix+"total_ns"] += s.elapsed.Load()
	out[prefix+"max_ns"] = max(out[prefix+"max_ns"], s.maximum.Load())
	out[prefix+"over100ms"] += s.over100.Load()
	out[prefix+"over250ms"] += s.over250.Load()
}
