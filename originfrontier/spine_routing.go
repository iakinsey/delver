package originfrontier

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// NativeRouting is an existing shard's durable discovery outbox. It is not a
// worker queue: its source receipt is committed with analysis, and the ordinary
// maintenance worker transfers bounded parts into destination scheduling state.
type NativeRouting struct {
	Source  string
	Parts   []RoutingPart
	Version uint8 `json:",omitempty"`
}

type RoutingPart struct {
	Sequence uint64
	Created  int64
	Source   string
	Target   string
	Work     []Work
	Edges    []report.URL
}

func (s *SpineStore) validateRouting(input *NativeRouting) ([]string, int, int, error) {
	if input == nil {
		return nil, 0, 0, nil
	}
	valid := func(raw string) bool {
		u, e := url.Parse(raw)
		return e == nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
	}
	if input.Version > 3 || !valid(input.Source) || !s.buckets[readyBucket(site.Key(input.Source), 4096)] || len(input.Parts) < 1 || len(input.Parts) > 8 {
		return nil, 0, 0, errors.New("bounded source-owned routing required")
	}
	refs := []string{input.Source}
	work, rows := 0, 0
	for _, part := range input.Parts {
		if input.Version >= 2 && (len(part.Work) > 64 || len(part.Edges) > 64) {
			return nil, 0, 0, errors.New("medium routing part exceeds bounds")
		}
		if input.Version == 1 && (len(part.Work) > 16 || len(part.Edges) > 16) {
			return nil, 0, 0, errors.New("small routing part exceeds bounds")
		}
		if part.Target == "" || len(part.Target) > 128 || len(nativeMetadataURLs(part.Target)) > 0 || part.Sequence != 0 || part.Created != 0 || part.Source != "" || len(part.Work)+len(part.Edges) == 0 {
			return nil, 0, 0, errors.New("invalid routing destination part")
		}
		work += len(part.Work)
		rows += len(part.Edges)
		if work > 128 || rows > 128 {
			return nil, 0, 0, errors.New("routing exceeds work or edge bound")
		}
		for _, w := range part.Work {
			u, e := url.Parse(w.URL)
			if e != nil || !valid(w.URL) || w.Origin != u.Scheme+"://"+u.Host || w.Site != site.Key(w.URL) || w.Depth < 0 || w.Hops < 0 || len(nativeMetadataURLs(w.MessageID, w.RequestID)) != 0 {
				return nil, 0, 0, errors.New("invalid routed work")
			}
			refs = append(refs, w.URL, w.Source, w.Scope)
			refs = append(refs, nativeMetadataURLs(w.Extra, w.LastError)...)
		}
		for _, edge := range part.Edges {
			if !valid(edge.URI) {
				return nil, 0, 0, errors.New("invalid routed edge")
			}
			refs = append(refs, edge.URI, edge.Origin)
		}
	}
	return refs, work, rows, nil
}

func (s *SpineStore) prepareRouting(view *spineView, batch *pebble.Batch, input *NativeRouting) error {
	for _, part := range input.Parts {
		for _, work := range part.Work {
			if work.Retry {
				if err := s.requirePreparedFormat(view, batch, 25); err != nil {
					return err
				}
			}
		}
		if view.Next == 0 || view.Next >= 1<<56 {
			return errors.New("routing sequence exhausted")
		}
		part.Sequence, part.Created, part.Source = view.Next, time.Now().UnixNano(), input.Source
		raw, err := json.Marshal(part)
		if err != nil {
			return err
		}
		if err = batch.Set(spineKey('R', part.Sequence), raw, nil); err != nil {
			return err
		}
		if err = batch.Set(routingTargetKey(part.Target, part.Sequence), nil, nil); err != nil {
			return err
		}
		view.Next++
		view.RoutingRecords++
		if err := adjustRoutingDebt(view, nil, &part); err != nil {
			return err
		}
	}
	view.routingAccounting = true
	minimum := 19
	if input.Version == 3 {
		if err := s.requirePreparedFormat(view, batch, 24); err != nil {
			return err
		}
	}
	if input.Version == 2 {
		// Source replay must preserve the persisted 64-record chunk identities.
		// Readers predating this layout must reject it before resuming work.
		minimum = 22
	}
	return s.requirePreparedFormat(view, batch, minimum)
}

func (s *SpineStore) RoutingParts(ctx context.Context, after uint64, limit int) ([]RoutingPart, error) {
	if limit < 1 || limit > 128 || after >= 1<<56 {
		return nil, errors.New("bounded routing read required")
	}
	v, err := s.acquireView()
	if err != nil {
		return nil, err
	}
	defer v.reader.release()
	iter, err := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('R', after+1), UpperBound: []byte{'S'}})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []RoutingPart
	size := 0
	for iter.First(); iter.Valid() && len(out) < limit; iter.Next() {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if len(iter.Key()) != 9 || len(iter.Value()) > maximumPageEventBytes {
			return nil, errors.New("invalid routing record")
		}
		if len(out) > 0 && size+len(iter.Value()) > maximumPageEventBytes {
			break
		}
		var part RoutingPart
		if err = json.Unmarshal(iter.Value(), &part); err != nil {
			return nil, err
		}
		if part.Sequence != binary.BigEndian.Uint64(iter.Key()[1:]) || part.Target == "" {
			return nil, errors.New("invalid routing identity")
		}
		size += len(iter.Value())
		out = append(out, part)
	}
	return out, iter.Error()
}

// Called only after destination receipts have synchronously committed. A lost
// retirement repeats delivery against those receipts; it cannot lose work.
func (s *SpineStore) RetireRouting(ctx context.Context, sequences []uint64) error {
	if len(sequences) < 1 || len(sequences) > 128 {
		return errors.New("bounded routing retirement required")
	}
	ids := append([]uint64(nil), sequences...)
	seen := map[uint64]bool{}
	for _, id := range ids {
		if id == 0 || id >= 1<<56 || seen[id] {
			return errors.New("invalid routing retirement identity")
		}
		seen[id] = true
	}
	return s.submit(ctx, spineRequest{retire: true, retireChangesView: true, apply: func(view *spineView, batch *pebble.Batch) error {
		changed := false
		for _, id := range ids {
			raw, closer, err := view.reader.Get(spineKey('R', id))
			if errors.Is(err, pebble.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			var part RoutingPart
			err = json.Unmarshal(raw, &part)
			closer.Close()
			if err != nil {
				return err
			}
			if view.RoutingRecords == 0 {
				return errors.New("routing counter underflow")
			}
			if err = batch.Delete(spineKey('R', id), nil); err != nil {
				return err
			}
			if err = batch.Delete(routingTargetKey(part.Target, id), nil); err != nil {
				return err
			}
			view.RoutingRecords--
			if err := adjustRoutingDebt(view, &part, nil); err != nil {
				return err
			}
			changed = true
		}
		if !changed {
			return errSpineAlreadyCommitted
		}
		return nil
	}}).err
}
