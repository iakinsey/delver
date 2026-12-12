package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

type receiptExportShard struct {
	store    *SpineStore
	snapshot *nativeURLReceiptSnapshot
	revision uint64
	frozen   bool
	rows     []report.URLReceipt
	done     bool
}

type receiptExport struct {
	shards []receiptExportShard
	fence  func() error
	policy *nativeAccountingSelector
	closed bool
	last   [32]byte
	seen   bool
}

// OpenURLReceiptSnapshot merges physical shards in URL-hash order, as required
// by the legacy report restore checksum. The caller must hold the source
// quiescent for migration; URL mutations and protection changes invalidate the
// export rather than mixing generations. At most 128 receipts per shard are
// buffered, independently of retained history size. Any Next error releases
// pinned views; callers reopen from their durable migration checkpoint.
func (q *PagedQueue) OpenURLReceiptSnapshot(ctx context.Context) (report.URLReceiptReader, error) {
	return q.OpenURLReceiptSnapshotAfter(ctx, nil)
}

// OpenURLReceiptSnapshotAfter resumes by indexed seek on each shard. It does
// not replay the already exported prefix to locate a checkpoint.
func (q *PagedQueue) OpenURLReceiptSnapshotAfter(ctx context.Context, after []byte) (report.URLReceiptReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(after) != 0 && len(after) != 32 {
		return nil, errors.New("receipt cursor must be an exact URL hash")
	}
	if len(q.backends) == 0 || len(q.backends) > 8 || q.options.Policy == nil {
		return nil, errors.New("owned native shards and protection required")
	}
	fence := q.options.Policy.WriteFence()
	policy := q.options.Policy.RecoveryPolicy()
	selector, err := newNativeAccountingSelector(policy.Entries, policy.Targets)
	if err != nil {
		return nil, err
	}
	out := &receiptExport{fence: fence, policy: selector}
	for _, backend := range q.backends {
		owned, ok := backend.(*SpinePageBackend)
		if !ok {
			out.Close()
			return nil, errors.New("native receipt export requires native shard ownership")
		}
		snapshot, err := owned.Store.openURLReceiptSnapshotAfter(ctx, after)
		if err != nil {
			out.Close()
			return nil, err
		}
		out.shards = append(out.shards, receiptExportShard{store: owned.Store, snapshot: snapshot, revision: snapshot.view.coldRevision, frozen: snapshot.view.Frozen})
	}
	if err := out.valid(ctx); err != nil {
		out.Close()
		return nil, err
	}
	return out, nil
}

func (s *receiptExport) valid(ctx context.Context) error {
	if s.closed {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.fence(); err != nil {
		return err
	}
	for _, shard := range s.shards {
		if shard.store.closing.Load() {
			return ErrClosed
		}
		current := shard.store.view.Load()
		if current.coldRevision != shard.revision || current.Frozen != shard.frozen {
			return errors.New("native receipt source changed during export")
		}
	}
	return nil
}

func (s *receiptExport) Next(ctx context.Context, limit int) (rows []report.URLReceipt, done bool, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
		}
	}()
	if limit < 1 || limit > 128 {
		return nil, false, errors.New("receipt export batch must contain 1–128 records")
	}
	if err := s.valid(ctx); err != nil {
		return nil, false, err
	}
	out := make([]report.URLReceipt, 0, limit)
	for len(out) < limit {
		selected := -1
		for node := range s.shards {
			shard := &s.shards[node]
			if len(shard.rows) == 0 && !shard.done {
				var err error
				shard.rows, shard.done, err = shard.snapshot.Next(ctx, 128)
				if err != nil {
					return nil, false, err
				}
			}
			if len(shard.rows) > 0 && (selected < 0 || bytes.Compare(shard.rows[0].Key[:], s.shards[selected].rows[0].Key[:]) < 0) {
				selected = node
			}
		}
		if selected < 0 {
			if err := s.valid(ctx); err != nil {
				return nil, false, err
			}
			return out, true, nil
		}
		row := s.shards[selected].rows[0]
		if s.seen && bytes.Compare(row.Key[:], s.last[:]) <= 0 {
			return nil, false, errors.New("duplicate or unordered native receipt ownership")
		}
		key := append([]byte{'U'}, row.Key[:]...)
		if s.policy.matches(row.Host, key) {
			return nil, false, errors.New("blocked native receipt requires cleanup before export")
		}
		s.shards[selected].rows = s.shards[selected].rows[1:]
		s.last, s.seen = row.Key, true
		out = append(out, row)
	}
	if err := s.valid(ctx); err != nil {
		return nil, false, err
	}
	return out, false, nil
}

func (s *receiptExport) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	for node := range s.shards {
		err = errors.Join(err, s.shards[node].snapshot.Close())
		s.shards[node].rows = nil
	}
	return err
}

// ResolveVisitedReceipts supplies only retained URL identities proven visited
// by the authoritative source. Imported legacy receipts can lack a URL string;
// their original terminal state remains in the retained legacy frontier.
// Known-but-unvisited receipts must not suppress the retained staged backlog.
// This is a bounded administrative lookup, not a worker or queue API.
func (q *PagedQueue) ResolveVisitedReceipts(ctx context.Context, rows []report.URLReceipt) ([]string, error) {
	return q.resolveSchedulingReceipts(ctx, rows, false)
}

// Scheduling history includes terminal attempts without an HTTP response.
// Keeping that fact separate prevents rollback from inventing visited counts.
func (q *PagedQueue) ResolveSchedulingReceipts(ctx context.Context, rows []report.URLReceipt) ([]string, error) {
	return q.resolveSchedulingReceipts(ctx, rows, true)
}

func (q *PagedQueue) resolveSchedulingReceipts(ctx context.Context, rows []report.URLReceipt, includeTerminal bool) ([]string, error) {
	if len(rows) < 1 || len(rows) > 128 || q.options.Policy == nil || len(q.backends) < 1 || len(q.backends) > 8 {
		return nil, errors.New("protected native receipt resolution requires 1–128 records")
	}
	fence := q.options.Policy.WriteFence()
	if err := fence(); err != nil {
		return nil, err
	}
	views := make(map[int]*spineView)
	stores := make(map[int]*SpineStore)
	defer func() {
		for _, view := range views {
			view.reader.release()
		}
	}()
	var uris []string
	metadataBytes := 0
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !row.Visited && !includeTerminal {
			continue
		}
		node := q.ownerIndex(site.Key(row.Host))
		view := views[node]
		if view == nil {
			owned, ok := q.backends[node].(*SpinePageBackend)
			if !ok {
				return nil, errors.New("receipt resolution requires native shard ownership")
			}
			var err error
			view, err = owned.Store.acquireView()
			if err != nil {
				return nil, err
			}
			views[node], stores[node] = view, owned.Store
		}
		key := append([]byte{'U'}, row.Key[:]...)
		raw, closer, err := view.reader.Get(key)
		if err != nil {
			return nil, err
		}
		var receipt nativeURLReceipt
		if len(raw) > maximumPageEventBytes {
			err = errors.New("receipt resolution exceeds metadata bound")
		} else {
			err = json.Unmarshal(raw, &receipt)
		}
		closer.Close()
		if err != nil {
			return nil, err
		}
		if receipt.ID == 0 || receipt.Host != row.Host || receipt.Responded != row.Visited {
			return nil, errors.New("visited receipt source changed or is inconsistent")
		}
		if !receipt.Responded && !receipt.TerminalSeen {
			continue
		}
		if receipt.URI == "" {
			continue
		}
		uri, host, err := report.Normalize(receipt.URI)
		if err != nil || uri != receipt.URI || host != row.Host || !bytes.Equal(key, nativeURLKey(uri)) {
			return nil, errors.New("visited receipt URL identity mismatch")
		}
		if err := q.options.Policy.Check(uri); err != nil {
			return nil, err
		}
		metadataBytes += len(uri)
		if metadataBytes > maximumPageEventBytes {
			return nil, errors.New("visited receipt resolution batch exceeds metadata bound")
		}
		uris = append(uris, uri)
	}
	for node, view := range views {
		current := stores[node].view.Load()
		if stores[node].closing.Load() || current.coldRevision != view.coldRevision || current.Frozen != view.Frozen {
			return nil, errors.New("visited receipt source changed during resolution")
		}
	}
	if err := fence(); err != nil {
		return nil, err
	}
	return uris, nil
}
