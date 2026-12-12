package originfrontier

// Removal input belongs to the same shard database, owner and report worker.
// A separate receiving watermark prevents an unrelated blocked positive event
// from delaying counters for a purge that has already physically completed.
import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

var nativeRemovalNextKey = []byte("native-url/removal-next")
var nativeRemovalRetiredKey = []byte("native-url/removal-retired")

func (s *SpineStore) urlRemovalHead(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	v, err := s.acquireView()
	if err != nil {
		return 0, err
	}
	defer v.reader.release()
	raw, c, err := v.reader.Get(nativeRemovalNextKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer c.Close()
	if len(raw) != 8 {
		return 0, errors.New("invalid native removal head")
	}
	return binary.BigEndian.Uint64(raw), nil
}
func (s *SpineStore) readURLRemovalSource(ctx context.Context, after uint64) ([]report.SourceReport, uint64, error) {
	v, err := s.acquireView()
	if err != nil {
		return nil, after, err
	}
	defer v.reader.release()
	it, err := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('D', after+1), UpperBound: []byte{'E'}})
	if err != nil {
		return nil, after, err
	}
	defer it.Close()
	var rows []report.SourceReport
	used := 0
	through := after
	for it.First(); it.Valid() && len(rows) < 128; it.Next() {
		if err = ctx.Err(); err != nil {
			return nil, after, err
		}
		if len(it.Key()) != 9 || len(it.Value()) > maximumPageEventBytes {
			return nil, after, errors.New("invalid native removal record")
		}
		var e ReportEffect
		if err = json.Unmarshal(it.Value(), &e); err != nil {
			return nil, after, err
		}
		if e.Sequence != binary.BigEndian.Uint64(it.Key()[1:]) || len(e.URLRemovals) == 0 || len(e.Edges)+len(e.Visited)+len(e.Repeated) > 0 || e.Record != nil {
			return nil, after, errors.New("invalid removal-only projection")
		}
		if used+len(e.URLRemovals) > 128 {
			break
		}
		used += len(e.URLRemovals)
		rows = append(rows, report.SourceReport{Sequence: int64(e.Sequence), AccountURLs: true, URLRemovals: e.URLRemovals})
		through = e.Sequence
	}
	return rows, through, it.Error()
}
func (s *SpineStore) projectURLRemovalPass(ctx context.Context) (uint64, error) {
	binding := s.accountingProjection.Load()
	head, err := s.urlRemovalHead(ctx)
	if err != nil || head == 0 {
		return 0, err
	}
	if binding == nil {
		return head, errors.New("removal projection requires report receiver")
	}
	source := binding.source + "/url-removals"
	position, err := binding.receiver.ReportSourceCheckpoint(ctx, source)
	if err != nil {
		return head, err
	}
	if position < 0 || uint64(position) > head {
		return head, errors.New("removal receiver exceeds source")
	}
	if uint64(position) < head {
		updates, through, e := s.readURLRemovalSource(ctx, uint64(position))
		if e != nil {
			return head - uint64(position), e
		}
		if len(updates) == 0 {
			return head - uint64(position), errors.New("removal projection input missing")
		}
		position, err = binding.receiver.ApplyReportSource(ctx, source, position, int64(through), updates)
		if err != nil {
			return head - uint64(position), err
		}
	}
	// This cursor and deletion are disposable: the receiver already committed
	// synchronously. Losing them repeats reclamation, never counter decrements.
	gcPending := false
	err = s.submit(ctx, spineRequest{retire: true, apply: func(v *spineView, b *pebble.Batch) error {
		it, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'D'}, UpperBound: spineKey('D', uint64(position)+1)})
		if e != nil {
			return e
		}
		defer it.Close()
		n := 0
		last := uint64(0)
		for it.First(); it.Valid() && n < 128; it.Next() {
			if e = ctx.Err(); e != nil {
				return e
			}
			if e = b.Delete(it.Key(), nil); e != nil {
				return e
			}
			n++
			last = binary.BigEndian.Uint64(it.Key()[1:])
		}
		if e = it.Error(); e != nil {
			return e
		}
		gcPending = it.Valid()
		if !gcPending {
			last = uint64(position)
		}
		if n == 0 {
			prior, e := s.preparedURLValue(v, nativeRemovalRetiredKey)
			if e != nil {
				return e
			}
			if len(prior) == 8 && binary.BigEndian.Uint64(prior) >= last {
				return errSpineAlreadyCommitted
			}
		}

		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], last)
		return b.Set(nativeRemovalRetiredKey, raw[:], nil)
	}}).err
	debt := head - uint64(position)
	if gcPending && debt == 0 {
		debt = 1
	}
	return debt, err
}
func (s *SpineStore) drainURLRemovals(ctx context.Context) error {
	for {
		debt, err := s.projectURLRemovalPass(ctx)
		if err != nil {
			return err
		}
		if debt == 0 {
			return nil
		}
	}
}

func (s *SpineStore) urlRemovalRetired(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	v, err := s.acquireView()
	if err != nil {
		return 0, err
	}
	defer v.reader.release()
	raw, c, err := v.reader.Get(nativeRemovalRetiredKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer c.Close()
	if len(raw) != 8 {
		return 0, errors.New("invalid removal retirement cursor")
	}
	return binary.BigEndian.Uint64(raw), nil
}
