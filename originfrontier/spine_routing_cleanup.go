package originfrontier

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

func cleanRoutingPart(part RoutingPart, match func(string) bool) (RoutingPart, bool, error) {
	changed := false
	if part.Source != "" && protection.References(part.Source, match) {
		part.Source, changed = "", true
	}
	work := make([]Work, 0, len(part.Work))
	for _, w := range part.Work {
		row, drop, clean, err := cleanStoredRequest(StoredRequest{Work: w}, match)
		if err != nil {
			return part, false, err
		}
		changed = changed || drop || clean
		if !drop {
			work = append(work, row.Work)
		}
	}
	part.Work = work
	edges := part.Edges[:0:0]
	for _, edge := range part.Edges {
		if match(edge.URI) {
			changed = true
			continue
		}
		if edge.Origin != "" && protection.References(edge.Origin, match) {
			edge.Origin, changed = "", true
		}
		edges = append(edges, edge)
	}
	part.Edges = edges
	return part, changed, nil
}

// The same bounded visitor handles ordinary purge and frozen-owner export
// verification. Physical removal is synchronous, unlike disposable retirement.
func (s *SpineStore) CleanupRouting(ctx context.Context, after uint64, match func(string) bool, remove bool) (cursor uint64, scanned int, done bool, err error) {
	cursor = after
	if after >= 1<<56 || match == nil {
		return after, 0, false, errors.New("invalid routing cleanup cursor")
	}
	process := func(view *spineView, batch *pebble.Batch) error {
		iter, e := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('R', after+1), UpperBound: []byte{'S'}})
		if e != nil {
			return e
		}
		defer iter.Close()
		size := 0
		for iter.First(); iter.Valid() && scanned < 128; iter.Next() {
			if e = ctx.Err(); e != nil {
				return e
			}
			if len(iter.Key()) != 9 || len(iter.Value()) > maximumPageEventBytes {
				return errors.New("invalid routing cleanup record")
			}
			if scanned > 0 && size+len(iter.Value()) > maximumPageEventBytes {
				break
			}
			size += len(iter.Value())
			var part RoutingPart
			if e = json.Unmarshal(iter.Value(), &part); e != nil {
				return e
			}
			clean, changed, e := cleanRoutingPart(part, match)
			if e != nil {
				return e
			}
			if changed {
				if !remove {
					return errors.New("matching routing metadata remains")
				}
				if len(clean.Work)+len(clean.Edges) == 0 {
					if view.RoutingRecords == 0 {
						return errors.New("routing cleanup counter underflow")
					}
					view.RoutingRecords--
					if e := adjustRoutingDebt(view, &part, nil); e != nil {
						return e
					}
					e = batch.Delete(iter.Key(), nil)
					if e == nil {
						e = batch.Delete(routingTargetKey(part.Target, part.Sequence), nil)
					}
				} else {
					if e := adjustRoutingDebt(view, &part, &clean); e != nil {
						return e
					}
					raw, encodeErr := json.Marshal(clean)
					if encodeErr != nil {
						return encodeErr
					}
					e = batch.Set(iter.Key(), raw, nil)
				}
				if e != nil {
					return e
				}
			}
			cursor = binary.BigEndian.Uint64(iter.Key()[1:])
			scanned++
		}
		done = !iter.Valid()
		if e := iter.Error(); e != nil {
			return e
		}
		if remove && batch.Count() == 0 {
			return errSpineAlreadyCommitted
		}
		return nil
	}
	if remove {
		err = s.submit(ctx, spineRequest{apply: process}).err
	} else {
		view, e := s.acquireSpineView(true)
		if e != nil {
			err = e
		} else {
			err = process(view, nil)
			view.reader.release()
		}
	}
	if err != nil {
		return after, 0, false, err
	}
	return
}
