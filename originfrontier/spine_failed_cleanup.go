package originfrontier

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

// Failed-delivery cleanup uses the existing bounded queue-cleanup cursor. Every
// destructive pass is synchronous, including an empty final fence; disposable
// report retirement cannot substitute for protection cleanup.
func (b *SpinePageBackend) CleanupFailed(ctx context.Context, afterSequence int64, afterSlot int, match func(string) bool, remove bool) (sequence int64, slot int, scanned int, done bool, err error) {
	sequence, slot = afterSequence, afterSlot
	if match == nil || afterSequence < 0 || afterSlot < -1 || afterSlot >= 128 {
		err = errors.New("invalid failed spine cleanup cursor")
		return
	}
	if err = ctx.Err(); err != nil {
		return
	}
	process := func(reader *pebble.Snapshot, batch *pebble.Batch, v *spineView) error {
		lower := spineKey('f', uint64(afterSequence))
		if afterSlot >= 0 {
			lower = spineSlotKey('f', afterSequence, afterSlot)
		}
		iter, e := reader.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: spineKey('f', 1<<56)})
		if e != nil {
			return e
		}
		defer iter.Close()
		totalBytes := 0
		iter.First()
		if iter.Valid() && afterSlot >= 0 && bytes.Equal(iter.Key(), lower) {
			iter.Next()
		}
		for iter.Valid() && scanned < 128 {
			if e = ctx.Err(); e != nil {
				return e
			}
			key, raw := iter.Key(), iter.Value()
			if len(key) != 10 || len(raw) > maximumPageEventBytes {
				return errors.New("invalid failed spine cleanup record")
			}
			if scanned > 0 && totalBytes+len(raw) > 8<<20 {
				break
			}
			totalBytes += len(raw)
			var row spineFailed
			if e = json.Unmarshal(raw, &row); e != nil {
				return e
			}
			clean, drop, changed, e := cleanStoredRequest(StoredRequest{Work: row.Work, Outputs: row.Outputs, Saved: row.Saved}, match)
			if e != nil {
				return e
			}
			if drop || changed {
				if !remove {
					return errors.New("matching failed spine metadata remains")
				}
				if drop {
					if v.Failed == 0 {
						return errors.New("failed spine counter underflow")
					}
					if e = batch.Delete(key, nil); e != nil {
						return e
					}
					v.Failed--
					v.Purged++
				} else {
					row.Work, row.Outputs, row.Saved = clean.Work, clean.Outputs, clean.Saved
					encoded, e := json.Marshal(row)
					if e != nil {
						return e
					}
					if e = batch.Set(key, encoded, nil); e != nil {
						return e
					}
				}
			}
			sequence, slot = int64(binary.BigEndian.Uint64(key[1:9])), int(key[9])
			scanned++
			iter.Next()
		}
		if e = iter.Error(); e != nil {
			return e
		}
		done = !iter.Valid()
		return nil
	}
	if remove {
		err = b.Store.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error { return process(v.reader.snapshot, batch, v) }}).err
	} else {
		view, e := b.Store.acquireSpineView(true)
		if e != nil {
			err = e
		} else {
			err = process(view.reader.snapshot, nil, nil)
			view.reader.release()
		}
	}
	if err != nil {
		sequence, slot, scanned, done = afterSequence, afterSlot, 0, false
	}
	return
}
