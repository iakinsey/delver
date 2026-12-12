package frontiercodec

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
)

// Imported IDs remain opaque and unchanged. Each bucket durably leases
// non-overlapping contiguous blocks above the manifest's captured ID ceiling.
// The block number interleaves virtual buckets, avoiding a global allocation
// write and assumptions that an old ID encodes its current site ownership.
const NewIDBase uint64 = 1 << 62
const IDRangeSize = 256

type IDRange struct{ Next, End uint64 }

func (r *IDRange) Take() (uint64, bool) {
	if r.Next >= r.End {
		return 0, false
	}
	id := r.Next
	r.Next++
	return id, true
}

func (l *Lab) ReserveIDs(ctx context.Context, owner Owner, bucket uint16) (result IDRange, err error) {
	if bucket >= VirtualBuckets {
		return result, errors.New("invalid virtual bucket")
	}
	err = l.WithURLMutation(owner, func(e Engine) error {
		l.manifestMu.Lock()
		actual := l.manifest.Buckets[bucket]
		l.manifestMu.Unlock()
		if int(actual) != owner.Shard {
			return ErrStaleOwner
		}
		key := append([]byte("allocation/"), byte(bucket>>8), byte(bucket))
		raw, err := e.Get(ctx, key)
		var counter uint64
		if err == nil {
			if len(raw) != 8 {
				return errors.New("invalid ID allocation checkpoint")
			}
			counter = binary.BigEndian.Uint64(raw)
		} else if err != ErrNotFound {
			return err
		}
		l.manifestMu.Lock()
		base := l.manifest.AllocationBase
		l.manifestMu.Unlock()
		allocated, err := bucketIDRange(base, bucket, counter)
		if err != nil {
			return err
		}
		var value [8]byte
		binary.BigEndian.PutUint64(value[:], counter+1)
		if err = e.Commit(ctx, []Mutation{{Record: Record{key, value[:]}}}); err != nil {
			return err
		}
		result = allocated
		return nil
	})
	return
}

func bucketIDRange(base uint64, bucket uint16, block uint64) (IDRange, error) {
	if bucket >= VirtualBuckets || base < NewIDBase || base > math.MaxInt64-IDRangeSize+1 {
		return IDRange{}, errors.New("invalid native ID allocation floor")
	}
	ceiling := (uint64(math.MaxInt64) - base - (IDRangeSize - 1)) / IDRangeSize
	if block > ceiling/VirtualBuckets {
		return IDRange{}, errors.New("bucket ID range exhausted")
	}
	ordinal := block*VirtualBuckets + uint64(bucket)
	if ordinal > ceiling {
		return IDRange{}, errors.New("bucket ID range exhausted")
	}
	first := base + ordinal*IDRangeSize
	return IDRange{Next: first, End: first + IDRangeSize}, nil
}
