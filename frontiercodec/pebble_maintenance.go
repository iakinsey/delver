package frontiercodec

import (
	"context"
	"github.com/cockroachdb/pebble/v2"
)

// StorageMetrics contains only engine counters, never keys or values.
func (s *Pebble) StorageMetrics() string { return s.db.Metrics().String() }

// CompactStoredRange is an offline laboratory diagnostic. It preserves the
// logical keyspace and uses the engine's cancellable supported compaction API.
// It is not part of any queue or worker interface.
func (s *Pebble) CompactStoredRange(ctx context.Context) error {
	it, err := s.db.NewIterWithContext(ctx, &pebble.IterOptions{})
	if err != nil {
		return err
	}
	if !it.First() {
		err := it.Error()
		closeErr := it.Close()
		if err != nil {
			return err
		}
		return closeErr
	}
	first := append([]byte(nil), it.Key()...)
	it.Last()
	last := append(append([]byte(nil), it.Key()...), 0)
	err = it.Error()
	closeErr := it.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return s.db.Compact(ctx, first, last, false)
}
