package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// PrepareLegacyWorkExport performs one bounded routing turn while the workspace
// holds the run paused. Discovery outboxes must reach their destination before
// pinning the work snapshot: otherwise a reverse projection could omit URLs
// whose source analysis committed just before shutdown. This transfers cold
// work without starting workers, leasing requests, or performing HTTP.
// The workspace checkpoints progress between calls and may cancel at any turn.
func (q *PagedQueue) PrepareLegacyWorkExport(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return q.routingDebt(), err
	}
	if q.pageClosing.Load() {
		return 0, ErrClosed
	}
	if q.options.Policy == nil {
		return 0, errors.New("legacy export requires current protection")
	}
	if q.routingDebt() == 0 {
		return 0, nil
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return q.routingDebt(), err
	}
	return q.routeDiscoveryPassPhased(ctx, sources)
}

// PrepareLegacyLifecycleExport completes only the persisted configuration and
// activity reconciliation. It does not expire history or promote a due revisit
// while the reverse operation is taking its snapshot.
func (q *PagedQueue) PrepareLegacyLifecycleExport(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if q.pageClosing.Load() {
		return 0, ErrClosed
	}
	if len(q.backends) < 1 || len(q.backends) > 8 || q.options.Policy == nil {
		return 0, errors.New("protected lifecycle owners required")
	}
	node := int((q.lifecycleTurn.Add(1) - 1) % uint64(len(q.backends)))
	owner, ok := q.backends[node].(*SpinePageBackend)
	if !ok {
		return 0, errors.New("native lifecycle owner required")
	}
	_, done, err := owner.Store.ReconcileLifecycleActivity(ctx, 32)
	if err != nil {
		return 0, err
	}
	if done {
		if _, _, err = owner.Store.ReconcileLifecyclePolicy(ctx, 32); err != nil {
			return 0, err
		}
	}
	var pending uint64
	for _, backend := range q.backends {
		owner, ok := backend.(*SpinePageBackend)
		if !ok {
			return 0, errors.New("native lifecycle owner required")
		}
		view, e := owner.Store.acquireView()
		if e != nil {
			return 0, e
		}
		for _, key := range [][]byte{lifecycleReconcileKey, lifecycleActivityCursorKey} {
			_, closer, e := view.reader.Get(key)
			if e == nil {
				closer.Close()
				pending++
			} else if !errors.Is(e, pebble.ErrNotFound) {
				view.reader.release()
				return 0, e
			}
		}
		view.reader.release()
	}
	return pending, nil
}

// RestoreLegacyWork is an optional paused-maintenance capability. The workspace
// operation owns pass ordering (deliveries before fresh work), its durable
// cursor, and the final backend switch. No workers or network requests start.
// Each destination write completes synchronously before its cursor advances.
func (q *PagedQueue) RestoreLegacyWork(ctx context.Context, job string, source *frontier.MigrationSource, destination queue.Queue, after string, deliveries bool, checkpoint func(string, int64) error) error {
	if job == "" || len(job) > 256 || source == nil || checkpoint == nil {
		return errors.New("paused legacy restoration requires a source, stable job and durable checkpoint")
	}
	target, ok := destination.(queue.NativeDeliveryRestore)
	if !ok {
		return errors.New("request queue does not declare native delivery restoration")
	}
	var cursor WorkExportCursor
	if after != "" {
		if err := json.Unmarshal([]byte(after), &cursor); err != nil {
			return err
		}
	}
	reader, err := q.OpenWorkExport(ctx, cursor)
	if err != nil {
		return err
	}
	defer reader.Close()
	for {
		batchID := fmt.Sprintf("fresh/%d/%d/%d/%t", cursor.Shard, cursor.Sequence, cursor.Slot, cursor.Failed)
		rows, next, done, err := reader.Next(ctx, 128)
		if err != nil {
			return err
		}
		var parents []string
		for _, row := range rows {
			if row.Work.Source != "" {
				parents = append(parents, row.Work.Source)
			}
		}
		// Evidence overlays precede this pass. Reuse imported numeric IDs;
		// allocate only missing post-activation source routing references.
		parentIDs, err := source.RestoreNativeSourceReferences(ctx, parents)
		if err != nil {
			return err
		}
		fresh := make([]frontier.NativePendingRestore, 0, len(rows))
		var restored int64
		for _, row := range rows {
			var metadata readyRequestMetadata
			if row.Work.Extra != "" {
				if err := json.Unmarshal([]byte(row.Work.Extra), &metadata); err != nil {
					return err
				}
			}
			owned := row.Dispatched || row.Failed || row.Saved || row.Work.QueueAttempts > 0 || metadata.Attempt > 0
			if owned != deliveries {
				continue
			}
			if id := parentIDs[row.Work.Source]; id != 0 {
				found := false
				for _, existing := range metadata.SourceOrigins {
					found = found || existing == id
				}
				if !found {
					metadata.SourceOrigins = append(metadata.SourceOrigins, id)
				}
			}
			scheduling := frontier.NativeSchedulingState{Origins: metadata.SourceOrigins, NormalPinned: !row.Work.Repeated && !row.Work.RepeatedExempt, Repeated: row.Work.Repeated}
			input := readyMessage(row.Work, types.Message{})
			var request message.FetcherRequest
			if err := json.Unmarshal(input.Message, &request); err != nil {
				return err
			}
			if !deliveries {
				fresh = append(fresh, frontier.NativePendingRestore{Request: request, ReadyAt: row.Work.ReadyAt, Origins: metadata.SourceOrigins, NormalPinned: scheduling.NormalPinned})
				continue
			}
			// A newly scheduled HTTP retry with no durable delivery/output must
			// retain its due time instead of entering the queue immediately.
			if !row.Dispatched && !row.Failed && !row.Saved && row.Work.QueueAttempts == 0 && metadata.Attempt > 0 {
				if err := source.RestoreNativeRetryState(ctx, job, input.ID, request, max(int64(1), row.Work.ReadyAt), scheduling); err != nil {
					return err
				}
				if err := target.SuppressNativeRestored(ctx, []string{request.URI}); err != nil {
					return err
				}
			} else {
				if err := source.RestoreNativeDeliveryState(ctx, job, input.ID, request, scheduling); err != nil {
					return err
				}
				if err := target.RestoreNativeDelivery(ctx, input, row.Outputs, row.Saved, row.Failed); err != nil {
					return err
				}
			}
			restored++
		}
		if len(fresh) > 0 {
			retire, err := source.StageNativePending(ctx, job, batchID, fresh)
			if err != nil {
				return err
			}
			var uris []string
			for i, entry := range fresh {
				if retire[i] {
					uris = append(uris, entry.Request.URI)
				}
			}
			if len(uris) > 0 {
				if err := target.SuppressNativeRestored(ctx, uris); err != nil {
					return err
				}
			}
			restored += int64(len(fresh))
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err := checkpoint(string(raw), restored); err != nil {
			return err
		}
		cursor = next
		if done {
			return nil
		}
	}
}
