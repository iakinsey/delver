package originfrontier

import (
	"context"
	"errors"
	"math"

	"github.com/cockroachdb/pebble/v2"
)

// receiptsMayMatch is an exact negative check over the existing authoritative
// host counters and URL hashes. Every receipt insertion/removal changes its host
// counter and total in the same shard transaction. A pinned view keeps those
// counters consistent while unrelated owners continue. Positive checks retain
// the ordinary receipt scan; arbitrary match callbacks cannot use this proof.
func (b *SpinePageBackend) receiptsMayMatch(ctx context.Context, selector *nativeAccountingSelector, observe func(int64)) (mayMatch bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if selector == nil || !selector.covered || selector.fence == nil {
		return true, nil
	}
	// Retain the existing pre-scan barrier: settle writes admitted before
	// protection activation before taking the accounting snapshot.
	if err := b.Store.policy.WaitWrites(ctx); err != nil {
		return true, err
	}
	if selector.fence != nil {
		if err := selector.fence(); err != nil {
			return true, err
		}
	}
	v, err := b.Store.acquireSpineView(true)
	if err != nil {
		return true, err
	}
	defer v.reader.release()
	mode, err := b.Store.preparedURLValue(v, []byte("native-url/projected"))
	if err != nil {
		return true, err
	}
	if len(mode) == 0 {
		return true, nil
	}
	if len(mode) != 1 || mode[0] != 1 {
		return true, errors.New("native URL accounting cutover is incomplete; cleanup must retry")
	}
	raw, err := b.Store.preparedURLValue(v, nativeURLTotalsKey)
	if err != nil {
		return true, err
	}
	totals, err := decodeNativeURLCounts(raw)
	if err != nil {
		return true, err
	}
	it, err := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'N'}, UpperBound: []byte{'O'}})
	if err != nil {
		return true, err
	}
	defer it.Close()
	var known, visited uint64
	inspected := int64(0)
	defer func() {
		if observe != nil && inspected%128 != 0 {
			observe(inspected % 128)
		}
		if !mayMatch && resultErr == nil {
			if err := ctx.Err(); err != nil {
				mayMatch = true
				resultErr = err
			}
		}
		if !mayMatch && resultErr == nil && selector.fence != nil {
			if err := selector.fence(); err != nil {
				mayMatch = true
				resultErr = err
			}
		}
	}()
	for it.First(); it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if len(it.Key()) < 2 || len(it.Key()) > 4096 {
			return true, errors.New("invalid native URL host counter key")
		}
		counts, err := decodeNativeURLCounts(it.Value())
		if err != nil {
			return true, err
		}
		if counts.Known == 0 || counts.Visited > counts.Known || known > math.MaxUint64-counts.Known || visited > math.MaxUint64-counts.Visited {
			return true, errors.New("invalid native URL host counters")
		}
		inspected++
		if observe != nil && inspected%128 == 0 {
			observe(128)
		}
		if selector.matcher.MatchesDomain(string(it.Key()[1:])) {
			return true, nil
		}
		known += counts.Known
		visited += counts.Visited
	}
	if err := it.Error(); err != nil {
		return true, err
	}
	if totals.Known != known || totals.Visited != visited {
		return true, errors.New("native URL host totals mismatch")
	}
	// URL-level entries can match opaque legacy receipts too. Their exact hash
	// lookup is required even when no host/domain counter matched.
	for i, h := range selector.hashes {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		key := append([]byte{'U'}, h[:]...)
		_, closer, err := v.reader.Get(key)
		if err == nil {
			closer.Close()
			return true, nil
		}
		if !errors.Is(err, pebble.ErrNotFound) {
			return true, err
		}
		if observe != nil && (i+1)%128 == 0 {
			observe(128)
		}
	}
	if observe != nil && len(selector.hashes)%128 != 0 {
		observe(int64(len(selector.hashes) % 128))
	}
	if selector.fence != nil {
		if err := selector.fence(); err != nil {
			return true, err
		}
	}
	// An already admitted mutation cannot introduce blocked receipts: native
	// publication, import and final writes all retain their policy write fence.
	return false, nil
}
