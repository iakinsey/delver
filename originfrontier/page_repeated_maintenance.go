package originfrontier

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	codec "github.com/iakinsey/delver/frontiercodec"
)

// ProcessRepeatedMaintenance uses the existing maintenance worker. Each turn
// visits bounded ready directories and processes at most eight observations. The
// eight cursors are disposable scan hints; durable job generations/cursors and
// destination receipts remain authoritative across cancellation and restart.
func (q *PagedQueue) ProcessRepeatedMaintenance(ctx context.Context) (bool, error) {
	settings := q.options.RepeatedPages
	if settings == nil || settings.Mode == "off" {
		return false, nil
	}
	if q.pageClosing.Load() {
		return false, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return false, err
	}
	at := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_family_reconciliation", time.Since(at))
		}
	}()
	turn := q.repeatedTurn.Add(1) - 1
	prefix := []byte("native/repeated-event-reconcile/")
	for step := 0; step < len(sources); step++ {
		node := (int(turn%uint64(len(sources))) + step) % len(sources)
		view, err := sources[node].Store.acquireSpineView(true)
		if err != nil {
			return false, err
		}
		reader := spineEvidenceReader{store: sources[node].Store, view: view}
		var after []byte
		if cursor := q.repeatedAfter[node].Load(); cursor != nil {
			after = []byte(*cursor)
		}
		rows, err := reader.Scan(ctx, prefix, after, 1)
		if err == nil && len(rows) == 0 && len(after) > 0 {
			rows, err = reader.Scan(ctx, prefix, nil, 1)
		}
		view.reader.release()
		if err != nil {
			return false, err
		}
		if len(rows) == 0 {
			continue
		}
		id := string(rows[0].Key[len(prefix):])
		digest, err := hex.DecodeString(id)
		if err != nil || len(digest) != 32 || int(q.options.Layout.Owners[RepeatedFamilyBucket(id)]) != node {
			return false, ErrFenced
		}
		// Advance the disposable fairness hint even when this job cannot progress.
		// A blocked/limited family must not pin the first entry of the directory.
		next := string(rows[0].Key)
		q.repeatedAfter[node].Store(&next)
		result, ack, err := q.ReconcileRepeatedOwnerPending(ctx, id, *settings)
		if errors.Is(err, codec.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if result.Limited || result.WaitingSource {
			return false, nil
		} // rely on existing polling; no wake spin
		if ack {
			q.signalReports()
		}
		return ack, nil
	}
	return false, nil
}
