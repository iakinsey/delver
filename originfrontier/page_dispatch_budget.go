package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/cockroachdb/pebble/v2"
)

var nativeDispatchTotalKey = []byte("native-budget/total")

// Native dispatch budgeting uses existing delivery records. The one delivery
// loop checks the shared total; the owning shard durably marks a first claim
// before it can reach a worker. Replay of that claim consumes no second credit.
func (q *PagedQueue) prepareDispatchBudget(ctx context.Context) error {
	if q.options.MaxDispatches < 0 {
		return errors.New("request budget must be nonnegative")
	}
	var total uint64
	for _, backend := range q.backends {
		native, ok := backend.(*SpinePageBackend)
		if !ok {
			if q.options.MaxDispatches == 0 {
				return nil
			}
			return errors.New("request budget requires native durable delivery accounting")
		}
		v, e := native.Store.acquireView()
		if e != nil {
			return e
		}
		raw, c, readError := v.reader.Get(nativeDispatchTotalKey)
		if readError == nil {
			var count uint64
			e = json.Unmarshal(raw, &count)
			c.Close()
			v.reader.release()
			if e != nil {
				return e
			}
			if count > math.MaxInt64 || total > math.MaxInt64-count {
				return errors.New("native dispatch count exhausted")
			}
			total += count
			continue
		}
		if !errors.Is(readError, pebble.ErrNotFound) {
			v.reader.release()
			return readError
		}
		count := v.Completed + v.Failed
		it, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'d'}, UpperBound: []byte{'e'}})
		if e != nil {
			v.reader.release()
			return e
		}
		for it.First(); it.Valid(); it.Next() {
			if e = ctx.Err(); e != nil {
				break
			}
			var state PageDeliveryState
			if e = json.Unmarshal(it.Value(), &state); e != nil {
				break
			}
			if state.Dispatched || state.Saved || state.Attempts > 0 {
				count++
			}
		}
		if e == nil {
			e = it.Error()
		}
		it.Close()
		v.reader.release()
		if e != nil {
			return e
		}
		if count > math.MaxInt64 || total > math.MaxInt64-count {
			return errors.New("native dispatch count exhausted")
		}
		total += count
		if e = native.Store.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
			prior, e := native.Store.preparedURLValue(v, nativeDispatchTotalKey)
			if e != nil {
				return e
			}
			if len(prior) > 0 {
				return errors.New("request budget changed during startup")
			}
			raw, e := json.Marshal(count)
			if e != nil {
				return e
			}
			if e = preparedURLSet(v, b, nativeDispatchTotalKey, raw); e != nil {
				return e
			}
			return native.Store.requirePreparedFormat(v, b, 28)
		}}).err; e != nil {
			return e
		}
	}
	q.dispatches.Store(int64(total))
	if q.options.MaxDispatches > 0 {
		q.dispatchAdmission.Store(&readyDispatchAdmission{claim: q.claimDispatchBudget})
	}
	return nil
}
func (q *PagedQueue) claimDispatchBudget(ctx context.Context, w Work) (bool, error) {
	var metadata readyRequestMetadata
	if e := json.Unmarshal([]byte(w.Extra), &metadata); e != nil {
		return false, e
	}
	if metadata.PageSequence < 1 || metadata.PageSlot < 0 || metadata.PageSlot >= 128 || w.MessageID == "" {
		return false, errors.New("durable page identity required for request budget")
	}
	store := q.backends[q.ownerIndex(w.Site)].(*SpinePageBackend).Store
	spent := false
	exhausted := false
	e := store.policy.GuardMany([]string{w.URL, w.Source, w.Scope}, func() error {
		return store.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
			value, ok := v.Pages.Get(spineKey('h', uint64(metadata.PageSequence)))
			if !ok || pageSlotDone(value.(SpinePage).Completed, metadata.PageSlot) {
				return errors.New("dispatch budget references retired work")
			}
			key := spineDeliveryKey(uint64(metadata.PageSequence), metadata.PageSlot)
			raw, e := store.preparedURLValue(v, key)
			if e != nil {
				return e
			}
			state := PageDeliveryState{MessageID: w.MessageID}
			if len(raw) > 0 {
				if e = json.Unmarshal(raw, &state); e != nil {
					return e
				}
				if state.MessageID != w.MessageID {
					return errors.New("dispatch budget identity changed")
				}
			}
			if state.Dispatched || state.Saved || state.Attempts > 0 {
				return errSpineAlreadyCommitted
			}
			if !metadata.BudgetPrepaid && q.options.MaxDispatches > 0 && q.dispatches.Load() >= q.options.MaxDispatches {
				exhausted = true
				return errSpineAlreadyCommitted
			}
			if e = store.prepareDispatchAccounting(v, b, w, &state); e != nil {
				return e
			}
			raw, e = json.Marshal(state)
			if e != nil {
				return e
			}
			if e = preparedURLSet(v, b, key, raw); e != nil {
				return e
			}
			if e = store.requirePreparedFormat(v, b, 28); e != nil {
				return e
			}
			spent = !metadata.BudgetPrepaid
			return nil
		}}).err
	})
	if e != nil {
		return false, e
	}
	if exhausted {
		q.PauseDispatch(true)
		return false, nil
	}
	if spent {
		q.dispatches.Add(1)
	}
	return true, nil
}

// Unlimited delivery accounting joins the existing outbox/attempt transaction;
// it adds no synchronous commit. Limited admission uses the same marker before
// delivery, so completion, replay and purging cannot refund consumed credits.
func (s *SpineStore) prepareDispatchAccounting(v *spineView, b *pebble.Batch, work Work, state *PageDeliveryState) error {
	if state.Dispatched {
		return nil
	}
	var metadata readyRequestMetadata
	// Extra remains opaque for custom producers. Only a valid native
	// annotation can declare already prepaid migration ownership.
	if work.Extra != "" {
		_ = json.Unmarshal([]byte(work.Extra), &metadata)
	}
	if !metadata.BudgetPrepaid && !state.Saved && state.Attempts == 0 {
		raw, e := s.preparedURLValue(v, nativeDispatchTotalKey)
		if e != nil {
			return e
		}
		var total uint64
		if len(raw) > 0 {
			if e = json.Unmarshal(raw, &total); e != nil {
				return e
			}
		}
		if total >= math.MaxInt64 {
			return errors.New("native dispatch count exhausted")
		}
		raw, e = json.Marshal(total + 1)
		if e != nil {
			return e
		}
		if e = preparedURLSet(v, b, nativeDispatchTotalKey, raw); e != nil {
			return e
		}
	}
	state.Dispatched = true
	return s.requirePreparedFormat(v, b, 28)
}

// ImportLegacyDispatchCount carries the original run's consumed request budget
// into native ownership. Its stable receipt makes operation replay additive
// exactly once. Migrated reserved/dispatched work is marked prepaid separately.
func (q *PagedQueue) ImportLegacyDispatchCount(ctx context.Context, identity string, count int64) error {
	if identity == "" || len(identity) > 192 || len(nativeMetadataURLs(identity)) > 0 || count < 0 {
		return errors.New("stable legacy dispatch checkpoint required")
	}
	store, ok := q.backends[0].(*SpinePageBackend)
	if !ok {
		return errors.New("native dispatch migration requires native ownership")
	}
	payload, e := json.Marshal(struct {
		Identity string
		Count    int64
	}{identity, count})
	if e != nil {
		return e
	}
	added := false
	e = store.Store.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		key := []byte("native-budget/legacy")
		old, e := store.Store.preparedURLValue(v, key)
		if e != nil {
			return e
		}
		if len(old) > 0 {
			if string(old) != string(payload) {
				return errors.New("legacy dispatch checkpoint changed during replay")
			}
			return errSpineAlreadyCommitted
		}
		raw, e := store.Store.preparedURLValue(v, nativeDispatchTotalKey)
		if e != nil {
			return e
		}
		var total int64
		if len(raw) > 0 {
			if e = json.Unmarshal(raw, &total); e != nil {
				return e
			}
		}
		if total < 0 || count > math.MaxInt64-total {
			return errors.New("legacy dispatch count overflows native accounting")
		}
		raw, e = json.Marshal(total + count)
		if e != nil {
			return e
		}
		if e = preparedURLSet(v, b, nativeDispatchTotalKey, raw); e != nil {
			return e
		}
		if e = preparedURLSet(v, b, key, payload); e != nil {
			return e
		}
		if e = store.Store.requirePreparedFormat(v, b, 28); e != nil {
			return e
		}
		added = true
		return nil
	}}).err
	if e == nil && added {
		q.dispatches.Add(count)
	}
	return e
}
