package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

func routingTargetKey(target string, sequence uint64) []byte {
	digest := sha256.Sum256([]byte(target))
	key := make([]byte, 41)
	key[0] = 'T'
	copy(key[1:33], digest[:])
	binary.BigEndian.PutUint64(key[33:], sequence)
	return key
}

func (s *SpineStore) hasRoutingTarget(ctx context.Context, target string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	v, err := s.acquireView()
	if err != nil {
		return false, err
	}
	defer v.reader.release()
	prefix := routingTargetKey(target, 0)[:33]
	s.routingIndexSeeks.Add(1)
	iter, err := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: routingTargetKey(target, 1), UpperBound: append(prefix, 0xff)})
	if err != nil {
		return false, err
	}
	defer iter.Close()
	found := iter.First()
	return found, iter.Error()
}

// Read only this destination's durable routing stream. Other destinations'
// payloads are never decoded, irrespective of how large their backlog grows.
func (s *SpineStore) RoutingPartsForTarget(ctx context.Context, target string, after uint64, limit int) ([]RoutingPart, error) {
	return s.routingPartsForTargetBudget(ctx, target, after, limit, 128, 128)
}

// The caller's remaining admission budget bounds decoding as well as returned
// work. An oversized head stays pending; no seek cursor advances past it.
func (s *SpineStore) routingPartsForTargetBudget(ctx context.Context, target string, after uint64, limit, workBudget, edgeBudget int) ([]RoutingPart, error) {
	if target == "" || after >= 1<<56 || limit < 1 || limit > 128 {
		return nil, errors.New("bounded destination routing read required")
	}
	if workBudget < 0 || workBudget > 128 || edgeBudget < 0 || edgeBudget > 128 {
		return nil, errors.New("invalid remaining routing budget")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if workBudget+edgeBudget == 0 {
		return nil, nil
	}
	v, err := s.acquireView()
	if err != nil {
		return nil, err
	}
	defer v.reader.release()
	prefix := routingTargetKey(target, 0)[:33]
	s.routingIndexSeeks.Add(1)
	iter, err := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: routingTargetKey(target, after+1), UpperBound: append(prefix, 0xff)})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []RoutingPart
	work, edges, size := 0, 0, 0
	for iter.First(); iter.Valid() && len(out) < limit; iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(iter.Key()) != 41 {
			return nil, errors.New("invalid routing target index")
		}
		sequence := binary.BigEndian.Uint64(iter.Key()[33:])
		raw, closer, err := v.reader.Get(spineKey('R', sequence))
		if err != nil {
			return nil, err
		}
		var part RoutingPart
		if len(raw) > maximumPageEventBytes {
			closer.Close()
			return nil, errors.New("oversized indexed routing part")
		}
		err = json.Unmarshal(raw, &part)
		size += len(raw)
		closer.Close()
		s.routingPartsDecoded.Add(1)
		if err != nil {
			return nil, err
		}
		if part.Target != target || part.Sequence != sequence {
			return nil, errors.New("routing target or sequence mismatch")
		}
		if len(part.Work) > 128 || len(part.Edges) > 128 || len(part.Work)+len(part.Edges) == 0 {
			return nil, errors.New("invalid indexed routing part bounds")
		}
		if work+len(part.Work) > workBudget || edges+len(part.Edges) > edgeBudget || len(out) > 0 && size > maximumPageEventBytes {
			break
		}
		work += len(part.Work)
		edges += len(part.Edges)
		out = append(out, part)
	}
	return out, iter.Error()
}
