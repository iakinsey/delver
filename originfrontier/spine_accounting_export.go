package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

type nativeURLReceiptSnapshot struct {
	view              *spineView
	iterator          *pebble.Iterator
	started, finished bool
}

func (s *SpineStore) openURLReceiptSnapshot(ctx context.Context) (*nativeURLReceiptSnapshot, error) {
	return s.openURLReceiptSnapshotAfter(ctx, nil)
}

func (s *SpineStore) openURLReceiptSnapshotAfter(ctx context.Context, after []byte) (*nativeURLReceiptSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(after) != 0 && len(after) != 32 {
		return nil, errors.New("receipt cursor must be an exact URL hash")
	}
	view, err := s.acquireSpineView(true)
	if err != nil {
		return nil, err
	}
	lower := []byte{'U'}
	if len(after) > 0 {
		lower = append(lower, after...)
		lower = append(lower, 0) // Strict successor, including a deleted cursor.
	}
	it, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: []byte{'V'}})
	if err != nil {
		view.reader.release()
		return nil, err
	}
	return &nativeURLReceiptSnapshot{view: view, iterator: it}, nil
}
func (s *nativeURLReceiptSnapshot) Next(ctx context.Context, limit int) ([]report.URLReceipt, bool, error) {
	if limit < 1 || limit > 128 || s.iterator == nil {
		return nil, false, errors.New("valid native receipt snapshot and batch1–128 required")
	}
	if s.finished {
		return nil, true, nil
	}
	it := s.iterator
	if !s.started {
		s.started = true
		it.First()
	}
	out := make([]report.URLReceipt, 0, limit)
	for it.Valid() && len(out) < limit {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if len(it.Key()) != 33 {
			return nil, false, errors.New("invalid native URL receipt key")
		}
		var record nativeURLReceipt
		if err := json.Unmarshal(it.Value(), &record); err != nil {
			return nil, false, err
		}
		if record.URI != "" && !bytes.Equal(it.Key(), nativeURLKey(record.URI)) {
			return nil, false, errors.New("native URI receipt hash mismatch")
		}
		var r report.URLReceipt
		copy(r.Key[:], it.Key()[1:])
		r.Host = record.Host
		r.Visited = record.Responded
		out = append(out, r)
		it.Next()
	}
	if err := it.Error(); err != nil {
		return nil, false, err
	}
	s.finished = !it.Valid()
	return out, s.finished, nil
}
func (s *nativeURLReceiptSnapshot) Close() error {
	if s.iterator == nil {
		return nil
	}
	err := s.iterator.Close()
	s.iterator = nil
	s.view.reader.release()
	return err
}
