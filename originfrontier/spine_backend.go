package originfrontier

// SpinePageBackend adapts shard-owned durable scheduling to the queue's page
// and delivery contracts.
import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

type SpinePageBackend struct{ Store *SpineStore }

var _ pageBackend = (*SpinePageBackend)(nil)

func spineDeliveryKey(sequence uint64, slot int) []byte {
	return append(spineKey('d', sequence), byte(slot))
}
func (b *SpinePageBackend) Append(ctx context.Context, id string, work []Work) (PageEvent, error) {
	pages, err := b.Store.Append(ctx, id, work)
	if err != nil {
		return PageEvent{}, err
	}
	if len(pages) != 1 {
		return PageEvent{}, errors.New("unexpected spine page count")
	}
	return PageEvent{Sequence: int64(pages[0].Sequence), Identity: id, Work: work, Completed: pages[0].Completed}, nil
}
func (b *SpinePageBackend) Frame(ctx context.Context, sequence int64) (PageEvent, error) {
	if sequence < 1 {
		return PageEvent{}, sql.ErrNoRows
	}
	frame, err := b.Store.Frame(ctx, uint64(sequence))
	if errors.Is(err, pebble.ErrNotFound) {
		err = sql.ErrNoRows
	}
	return frame, err
}
func (b *SpinePageBackend) Read(ctx context.Context, after int64) ([]PageEvent, error) {
	view, err := b.Store.acquireView()
	if err != nil {
		return nil, err
	}
	defer view.reader.release()
	iter := view.Pages.Root().Iterator()
	iter.SeekLowerBound(spineKey('h', uint64(max(0, after))+1))
	var out []PageEvent
	count := 0
	for {
		_, value, found := iter.Next()
		if !found {
			break
		}
		page := value.(SpinePage)
		if count+page.Count > 128 {
			break
		}
		frame, err := b.Frame(ctx, int64(page.Sequence))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, frame)
		count += page.Count
	}
	return out, nil
}
func (b *SpinePageBackend) BuildOriginDirectory(context.Context) (bool, error) { return true, nil }
func (b *SpinePageBackend) PromoteDueOrigins(context.Context, int64) error     { return nil }
func (b *SpinePageBackend) ReadyOriginHeads(ctx context.Context, after PageOriginHead, limit int, strategies ...Strategy) ([]PageOriginHead, error) {
	strategy := HostDiverse
	if len(strategies) > 0 {
		strategy = strategies[0]
	}
	return b.readyHeads(ctx, after, limit, strategy, -1)
}
func (b *SpinePageBackend) ReadyClassHeads(ctx context.Context, after PageOriginHead, limit int, strategy Strategy, class int) ([]PageOriginHead, error) {
	if class < 0 || class >= priorityClassCount {
		return nil, errors.New("invalid spine priority class")
	}
	return b.readyHeads(ctx, after, limit, strategy, class)
}
func (b *SpinePageBackend) readyHeads(ctx context.Context, after PageOriginHead, limit int, strategy Strategy, class int) ([]PageOriginHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 128 {
		return nil, errors.New("bounded spine head read required")
	}
	view := b.Store.view.Load()
	if view.Frozen {
		return nil, ErrFenced
	}
	directory := view.ReadyOrigins
	if class >= 0 {
		directory = view.ClassOrigins[class]
	}
	if directory == nil {
		return nil, nil
	}
	iter := directory.Root().Iterator()
	var cursor []byte
	if after.Origin != "" {
		cursor = spineReadyKey(after.ReadyAt, after.Origin)
	}
	iter.SeekLowerBound(cursor)
	var out []PageOriginHead
	for len(out) < limit {
		key, raw, ok := iter.Next()
		if !ok {
			break
		}
		if len(cursor) > 0 && bytes.Compare(key, cursor) <= 0 {
			continue
		}
		name := raw.(string)
		value, ok := view.Origins.Get([]byte(name))
		if !ok {
			return nil, errors.New("spine readiness directory lost origin")
		}
		page, ok := spineOriginHead(value.(spineOrigin), strategy, class, view.PatternEnabled)
		if !ok {
			return nil, errors.New("spine readiness directory lost class head")
		}
		if page.ReadyAt > b.Store.clockNow().UnixNano() {
			break
		}
		out = append(out, PageOriginHead{ReadinessEpoch: value.(spineOrigin).ReadinessEpoch, Origin: name, Sequence: int64(page.Sequence), ReadyAt: page.ReadyAt})
	}
	return out, ctx.Err()
}
func (b *SpinePageBackend) Counters(context.Context) (map[string]int64, error) {
	v := b.Store.view.Load()
	var dispatched int64
	raw, c, e := b.Store.db.Get(nativeDispatchTotalKey)
	if e == nil {
		e = json.Unmarshal(raw, &dispatched)
		c.Close()
	}
	if e != nil && !errors.Is(e, pebble.ErrNotFound) {
		return nil, e
	}
	return map[string]int64{"dispatched": dispatched, "pending": int64(v.Pending), "completed": int64(v.Completed), "failed": int64(v.Failed), "purged": int64(v.Purged)}, nil
}
func (b *SpinePageBackend) Complete(ctx context.Context, sequence int64, slots []int) (bool, error) {
	if sequence < 1 {
		return false, errors.New("invalid spine sequence")
	}
	err := b.Store.Complete(ctx, uint64(sequence), slots)
	_, present := b.Store.view.Load().Pages.Get(spineKey('h', uint64(sequence)))
	return !present, err
}
func (b *SpinePageBackend) FrameDeliveries(ctx context.Context, sequence int64) (map[int]PageDeliveryState, error) {
	view, err := b.Store.acquireView()
	if err != nil {
		return nil, err
	}
	defer view.reader.release()
	lower := spineKey('d', uint64(sequence))
	upper := spineKey('d', uint64(sequence)+1)
	iter, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	out := map[int]PageDeliveryState{}
	var bytes int
	for iter.First(); iter.Valid(); iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := iter.Key()
		if len(key) != 10 {
			return nil, errors.New("invalid spine delivery key")
		}
		bytes += len(iter.Value())
		if bytes > 64<<20 {
			return nil, errors.New("spine delivery frame exceeds byte bound")
		}
		var state PageDeliveryState
		if err = json.Unmarshal(iter.Value(), &state); err != nil {
			return nil, err
		}
		out[int(key[9])] = state
	}
	return out, iter.Error()
}
func (b *SpinePageBackend) changeDelivery(ctx context.Context, sequence int64, slot int, id string, outputs []types.Message, save bool, attempt int) error {
	return b.changeDeliveryCause(ctx, sequence, slot, id, outputs, save, attempt, "")
}
func (b *SpinePageBackend) changeDeliveryCause(ctx context.Context, sequence int64, slot int, id string, outputs []types.Message, save bool, attempt int, cause string) error {
	if sequence < 1 || slot < 0 || slot >= 128 || id == "" || len(nativeMetadataURLs(id)) > 0 {
		return errors.New("invalid spine delivery")
	}
	frame, err := b.Frame(ctx, sequence)
	if err != nil {
		return err
	}
	if slot >= len(frame.Work) || frame.Work[slot].URL == "" {
		return protection.ErrBlocked
	}
	work := frame.Work[slot]
	cause = b.Store.policy.FailureCause(cause)
	refs := append([]string{work.URL, work.Source, work.Scope}, nativeMetadataURLs(cause)...)
	var clean []types.Message
	if save {
		for _, out := range outputs {
			if out.MessageType != types.FetcherResponseType {
				return errors.New("spine accepts fetch-response metadata only")
			}
			raw, err := b.Store.policy.SanitizePayload(out.Message)
			if err != nil {
				return err
			}
			if raw == nil && len(out.Message) > 0 {
				continue
			}
			out.Message = raw
			clean = append(clean, out)
			refs = append(refs, protection.PayloadURLs(raw)...)
		}
	}
	return b.Store.policy.GuardMany(refs, func() error {
		// Independent outbox keys may share the existing waiting-input sync.
		// Duplicate saves/retries of one slot retain separate owner turns.
		return b.Store.submit(ctx, spineRequest{groupable: true, nativeKey: string(spineDeliveryKey(uint64(sequence), slot)), nativeRows: 1, apply: func(view *spineView, batch *pebble.Batch) error {
			value, found := view.Pages.Get(spineKey('h', uint64(sequence)))
			if !found {
				return sql.ErrNoRows
			}
			page := value.(SpinePage)
			if slot >= page.Count || pageSlotDone(page.Completed, slot) {
				return errors.New("spine delivery already completed")
			}
			key := spineDeliveryKey(uint64(sequence), slot)
			state := PageDeliveryState{MessageID: id}
			raw, c, err := b.Store.readGet(key)
			if err == nil {
				err = json.Unmarshal(raw, &state)
				c.Close()
				if err != nil {
					return err
				}
				if state.MessageID != id {
					return errors.New("spine delivery identity conflict")
				}
			} else if !errors.Is(err, pebble.ErrNotFound) {
				return err
			}
			if err = b.Store.prepareDispatchAccounting(view, batch, work, &state); err != nil {
				return err
			}
			if save {
				if !state.Saved {
					if b.Store.httpRetryPolicy.Load() != nil {
						if e := b.Store.prepareHTTPRetries(view, batch, fmt.Sprintf("%d/%d/%s", sequence, slot, id), work, clean); e != nil {
							return e
						}
					}
					if e := b.Store.prepareAnalysisActivity(view, batch, work, clean); e != nil {
						return e
					}
				}
				state.Outputs = clean
				state.Saved = true
			}
			if attempt > state.Attempts {
				state.LastError = cause
				if err = b.Store.requirePreparedFormat(view, batch, 30); err != nil {
					return err
				}
			}
			state.Attempts = max(state.Attempts, attempt)
			raw, err = json.Marshal(state)
			if err != nil {
				return err
			}
			if len(raw) > maximumPageEventBytes {
				return errors.New("spine outbox exceeds byte bound")
			}
			return batch.Set(key, raw, nil)
		}}).err
	})
}
func (b *SpinePageBackend) SaveDelivery(ctx context.Context, sequence int64, slot int, id string, out []types.Message) error {
	return b.changeDelivery(ctx, sequence, slot, id, out, true, 0)
}
func (b *SpinePageBackend) RetryDelivery(ctx context.Context, sequence int64, slot int, id string, attempt int) error {
	if attempt < 1 {
		return errors.New("invalid spine attempt")
	}
	return b.changeDelivery(ctx, sequence, slot, id, nil, false, attempt)
}
func (b *SpinePageBackend) SetController(*flow.Controller) {}
func (b *SpinePageBackend) Close() error                   { return b.Store.Close() }

// Bounded read-ahead in the existing per-origin index. Already materialized
// pages need not complete before another page of that origin/class can enter
// the bounded resident workbench. No URL-history scan or new durable state.
func (b *SpinePageBackend) nextClassPage(ctx context.Context, origin string, strategy Strategy, class int, previous uint64, current int64, complete bool) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	view := b.Store.view.Load()
	if view.Frozen {
		return 0, false, ErrFenced
	}
	if uint64(current) > previous {
		return 0, false, nil
	} // a newly preferred head wins
	raw, ok := view.Pages.Get(spineKey('h', previous))
	if !ok {
		return 0, false, nil
	}
	page := raw.(SpinePage)
	var key []byte
	for _, ref := range page.Refs {
		if ref.Origin == origin && spinePageClass(ref) == class {
			candidate := spineOrder(ref, strategy == DepthFirst)
			if key == nil || bytes.Compare(candidate, key) < 0 {
				key = candidate
			}
		}
	}
	if key == nil {
		return 0, false, nil
	}
	if !complete {
		return int64(previous), true, nil
	}
	raw, ok = view.Origins.Get([]byte(origin))
	if !ok {
		return 0, false, nil
	}
	entry := raw.(spineOrigin)
	tree := patternGroupTree(entry, strategy == DepthFirst)
	it := tree.seek(key)
	for visit := 0; visit < 129; visit++ {
		k, candidate, found := it.next()
		if !found || len(k) == 0 || int(k[0]) != class {
			return 0, false, nil
		}
		if candidate.Sequence == previous {
			continue
		}
		if candidate.ReadyAt > b.Store.clockNow().UnixNano() {
			return 0, false, nil
		}
		return int64(candidate.Sequence), true, nil
	}
	return 0, false, errors.New("origin page references exceed bounded read-ahead")
}

func (b *SpinePageBackend) retryDeliveryCause(ctx context.Context, sequence int64, slot int, id string, attempt int, cause string) error {
	if attempt < 1 {
		return errors.New("invalid spine attempt")
	}
	return b.changeDeliveryCause(ctx, sequence, slot, id, nil, false, attempt, cause)
}
