package originfrontier

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

var lifecycleActivityCursorKey = []byte("lifecycle/activity-reconcile")

type lifecycleActivityCursor struct {
	Sequence uint64
	Slot     int
}

// Only active pages are traversed. New appends, output saves and completions
// maintain their references concurrently; the durable cursor resumes at a slot
// even when cleanup deletes its page between maintenance deliveries.
func (s *SpineStore) ReconcileLifecycleActivity(ctx context.Context, limit int) (scanned int, done bool, err error) {
	if limit < 1 || limit > 128 {
		return 0, false, errors.New("bounded activity reconciliation required")
	}
	var refs []string
	fence := s.policy.WriteFence()
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, batch *pebble.Batch) error {
		raw, e := s.preparedURLValue(v, lifecycleActivityCursorKey)
		if e != nil {
			return e
		}
		if len(raw) == 0 {
			done = true
			return errSpineAlreadyCommitted
		}
		var cursor lifecycleActivityCursor
		if e = json.Unmarshal(raw, &cursor); e != nil {
			return e
		}
		if cursor.Slot < 0 || cursor.Slot >= 128 {
			return errors.New("invalid activity migration cursor")
		}
		iter := v.Pages.Root().Iterator()
		iter.SeekLowerBound(spineKey('h', cursor.Sequence))
		size := 0
		for scanned < limit {
			_, value, ok := iter.Next()
			if !ok {
				done = true
				break
			}
			page := value.(SpinePage)
			start := 0
			if page.Sequence == cursor.Sequence {
				start = cursor.Slot
			}
			payload, e := s.preparedURLValue(v, spineKey('p', page.Sequence))
			if e != nil {
				return e
			}
			if scanned > 0 && size+len(payload) > maximumPageEventBytes {
				break
			}
			size += len(payload)
			work, e := decodePage(payload)
			if e != nil {
				return e
			}
			if len(work) != page.Count || start >= len(work) {
				return errors.New("activity migration page or slot mismatch")
			}
			for slot := start; slot < len(work) && scanned < limit; slot++ {
				if e = ctx.Err(); e != nil {
					return e
				}
				cursor = lifecycleActivityCursor{page.Sequence, slot + 1}
				if cursor.Slot == len(work) {
					cursor = lifecycleActivityCursor{page.Sequence + 1, 0}
				}
				scanned++
				if pageSlotDone(page.Completed, slot) {
					continue
				}
				uri, _, e := report.Normalize(work[slot].URL)
				if e != nil {
					return e
				}
				if e = s.policy.Check(uri); errors.Is(e, protection.ErrBlocked) {
					continue
				} else if e != nil {
					return e
				}
				refs = append(refs, uri)
				if e = preparedURLSet(v, batch, lifecyclePendingKey(uri, page.Sequence, slot), []byte(uri)); e != nil {
					return e
				}
				delivery, e := s.preparedURLValue(v, spineDeliveryKey(page.Sequence, slot))
				if e != nil {
					return e
				}
				if len(delivery) > 0 {
					var state PageDeliveryState
					if e = json.Unmarshal(delivery, &state); e != nil {
						return e
					}
					if state.Saved {
						if e = s.prepareAnalysisActivity(v, batch, work[slot], state.Outputs); e != nil {
							return e
						}
					}
				}
			}
		}
		if done {
			return preparedURLSet(v, batch, lifecycleActivityCursorKey, nil)
		}
		raw, e = json.Marshal(cursor)
		if e != nil {
			return e
		}
		return preparedURLSet(v, batch, lifecycleActivityCursorKey, raw)
	}}).err
	return
}

func (s *SpineStore) finishLegacyAnalysisActivity(ctx context.Context, work Work) error {
	if work.RequestID == "" {
		return nil
	}
	canonical, _, err := report.Normalize(work.URL)
	if err != nil {
		return err
	}
	work.URL = canonical
	return s.policy.GuardMany([]string{work.URL}, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			raw, e := s.preparedURLValue(v, lifecycleAnalysisKey(work.URL, work.RequestID))
			if e != nil {
				return e
			}
			if len(raw) == 0 {
				pending, e := s.preparedURLValue(v, lifecycleActivityCursorKey)
				if e != nil {
					return e
				}
				if len(pending) == 0 {
					return errSpineAlreadyCommitted
				}
				finished, e := s.preparedURLValue(v, lifecycleFinishedKey(work.URL, work.RequestID))
				if e != nil {
					return e
				}
				if len(finished) > 0 {
					if string(finished) != work.URL {
						return errors.New("finished analysis identity mismatch")
					}
					return errSpineAlreadyCommitted
				}
				return s.prepareFinishAnalysis(v, batch, work)
			}
			if actual, _, e := readLifecycleAnalysisReference(raw); e != nil || actual != work.URL {
				return errors.New("analysis activity identity mismatch")
			}
			return s.prepareFinishAnalysis(v, batch, work)
		}}).err
	})
}
