package originfrontier

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

var errSpineCleanupChanges = errors.New("matching spine page metadata remains")

// The private cleanup cursor packs page sequence and slot. It remains valid if
// that page is deleted between passes. No URL-history index is traversed.
func (b *SpinePageBackend) Cleanup(ctx context.Context, after int64, match func(string) bool, remove bool) (cursor int64, scanned, deleted, rewritten int, done bool, err error) {
	cursor = after
	if after < 0 || match == nil {
		err = errors.New("invalid spine cleanup cursor")
		return
	}
	if err = ctx.Err(); err != nil {
		return
	}
	process := func(snapshot *pebble.Snapshot, batch *pebble.Batch, view *spineView) error {
		sequence, start := uint64(after)>>7, int(after&127)+1
		iter := view.Pages.Root().Iterator()
		iter.SeekLowerBound(spineKey('h', sequence))
		totalBytes := 0
		for {
			_, value, found := iter.Next()
			if !found {
				done = true
				return nil
			}
			old := value.(SpinePage)
			if old.Sequence > sequence {
				start = 0
			}
			if start >= old.Count {
				continue
			}
			if scanned >= 128 || totalBytes >= 8<<20 {
				return nil
			}
			raw, closer, e := snapshot.Get(spineKey('p', old.Sequence))
			if e != nil {
				return e
			}
			work, e := decodePage(raw)
			totalBytes += len(raw)
			closer.Close()
			if e != nil {
				return e
			}
			if len(work) != old.Count {
				return errors.New("spine cleanup frame mismatch")
			}
			page := old
			changed := false
			lastProcessed := start - 1
			for slot := start; slot < len(work); slot++ {
				if e = ctx.Err(); e != nil {
					return e
				}
				if scanned >= 128 {
					break
				}
				deliveryKey := spineDeliveryKey(old.Sequence, slot)
				var state PageDeliveryState
				raw, closer, e := snapshot.Get(deliveryKey)
				present := e == nil
				if present {
					if len(raw) > maximumPageEventBytes {
						closer.Close()
						return errors.New("oversized spine cleanup outbox")
					}
					if scanned > 0 && totalBytes+len(raw) > 8<<20 {
						closer.Close()
						break
					}
					totalBytes += len(raw)
					e = json.Unmarshal(raw, &state)
					closer.Close()
				} else if errors.Is(e, pebble.ErrNotFound) {
					e = nil
				}
				if e != nil {
					return e
				}
				if state.LastError != "" {
					work[slot].LastError = state.LastError
				}
				clean, drop, change, e := cleanStoredRequest(StoredRequest{Work: work[slot], Outputs: state.Outputs, Saved: state.Saved}, match)
				if e != nil {
					return e
				}
				if work[slot].URL == "" && pageSlotDone(page.Completed, slot) {
					drop = present
				}
				if drop || change {
					if batch == nil {
						return errSpineCleanupChanges
					}
					if drop {
						if work[slot].URL != "" {
							deleted++
						}
						if !pageSlotDone(page.Completed, slot) {
							if view.Pending == 0 {
								return errors.New("spine cleanup pending counter underflow")
							}
							view.Pending--
							view.Purged++
						}
						work[slot] = Work{}
						pageSetDone(&page.Completed, slot)
						if e = batch.Delete(deliveryKey, nil); e != nil {
							return e
						}
					} else {
						work[slot] = clean.Work
						rewritten++
						if present {
							state.Outputs, state.Saved = clean.Outputs, clean.Saved
							state.LastError = clean.Work.LastError
							encoded, e := json.Marshal(state)
							if e != nil {
								return e
							}
							if e = batch.Set(deliveryKey, encoded, nil); e != nil {
								return e
							}
						}
					}
					changed = true
				}
				scanned++
				lastProcessed = slot
				cursor = int64(old.Sequence<<7 | uint64(slot))
			}
			if changed {
				*view = spineRemove(*view, old)
				if pageAllDone(page.Completed, page.Count) {
					for _, key := range [][]byte{spineKey('h', old.Sequence), spineKey('p', old.Sequence)} {
						if e = batch.Delete(key, nil); e != nil {
							return e
						}
					}
				} else {
					page = rebuildSpinePage(page, work)
					raw, e := encodePage(work)
					if e != nil {
						return e
					}
					header, e := json.Marshal(page)
					if e != nil {
						return e
					}
					if e = batch.Set(spineKey('p', page.Sequence), raw, nil); e != nil {
						return e
					}
					if e = batch.Set(spineKey('h', page.Sequence), header, nil); e != nil {
						return e
					}
					*view = spineInsert(*view, page)
					if err := b.Store.restoreNativeOriginStates(view, page.Refs); err != nil {
						return err
					}
				}
			}
			if lastProcessed < old.Count-1 {
				return nil
			}
			// Mark the rest of a short frame consumed; a removed frame needs no seek key.
			cursor = int64(old.Sequence<<7 | 127)
			start = 0
		}
	}
	// Inspect immutable frames without owning the mutation mailbox. An
	// unchanged intermediate scan has no durable effect to acknowledge.
	v, e := b.Store.acquireSpineView(true)
	if e != nil {
		err = e
	} else {
		copyView := *v
		err = process(v.reader.snapshot, nil, &copyView)
		v.reader.release()
	}
	if remove && errors.Is(err, errSpineCleanupChanges) {
		cursor, scanned, deleted, rewritten, done = after, 0, 0, 0, false
		// Re-read under the owner: completions, retries and another cleanup may
		// have changed the inspected frames. Every changed page still Syncs.
		err = b.Store.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			return process(v.reader.snapshot, batch, v)
		}}).err
	} else if remove && err == nil && done {
		// An earlier disposable GC may have removed the final physical copy
		// without Sync. Retain one authoritative final barrier, even when this
		// scan found nothing to delete. Do not Sync each unchanged prefix.
		err = b.Store.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error { return ctx.Err() }}).err
	}
	if err != nil {
		cursor, scanned, deleted, rewritten, done = after, 0, 0, 0, false
	}
	return
}

// Retain slot identity and traversal metadata while rebuilding only the affected
// page's compact origin heads. Removed slots must not retain blocked hostnames.
func rebuildSpinePage(page SpinePage, work []Work) SpinePage {
	page.Refs = nil
	first := true
	type key struct {
		origin, site, pattern string
		depth, hops           int
		repeated, retry       bool
		ready                 int64
	}
	positions := map[key]int{}
	for slot, w := range work {
		if w.URL == "" {
			continue
		}
		if first {
			page.Origin, page.Site, page.Depth, page.Hops, page.Repeated, page.Retry, page.ReadyAt = w.Origin, w.Site, w.Depth, w.Hops, w.Repeated, w.Retry, w.ReadyAt
			first = false
		}
		k := key{w.Origin, w.Site, workPattern(w, page.PatternIndexed), w.Depth, w.Hops, w.Repeated, w.Retry, w.ReadyAt}
		i, found := positions[k]
		if !found {
			i = len(page.Refs)
			positions[k] = i
			page.Refs = append(page.Refs, SpinePage{Pattern: workPattern(w, page.PatternIndexed), Sequence: page.Sequence, Origin: w.Origin, Site: w.Site, Depth: w.Depth, Hops: w.Hops, Repeated: w.Repeated, Retry: w.Retry, ReadyAt: w.ReadyAt, Ref: i})
		}
		pageSetDone(&page.Refs[i].Slots, slot)
		page.Refs[i].Count++
	}
	return page
}
