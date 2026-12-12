package originfrontier

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

// WorkExportCursor identifies the next physical slot, not an offset into a
// materialized result set. It remains seekable after an earlier page is retired.
// The maintenance operation must keep the source quiescent across reopenings.
type WorkExportCursor struct {
	Shard    int
	Sequence uint64
	Slot     int
	Failed   bool
}

type ExportedWork struct {
	Dispatched bool
	StoredRequest
	Shard    int
	Sequence uint64
	Slot     int
	Failed   bool
}

type workExportShard struct {
	store  *SpineStore
	view   *spineView
	pageID string
}

// WorkExport is an administrative snapshot, not a worker queue or a scheduler.
// Pending deliveries include their durable outbox and retry count; terminal
// failures are exported separately rather than silently becoming fresh work.
type WorkExport struct {
	shards        []workExportShard
	cursor        WorkExportCursor
	fence         func() error
	policy        *protection.Policy
	closed        bool
	frame         []Work
	frameShard    int
	frameSequence uint64
}

func (q *PagedQueue) OpenWorkExport(ctx context.Context, cursor WorkExportCursor) (*WorkExport, error) {
	if len(q.backends) < 1 || len(q.backends) > 8 || q.options.Policy == nil {
		return nil, errors.New("owned native shards and protection required")
	}
	if cursor.Shard < 0 || cursor.Shard > len(q.backends) || cursor.Sequence >= 1<<56 || cursor.Slot < 0 || cursor.Slot > 128 || cursor.Sequence == 0 && cursor.Slot != 0 {
		return nil, errors.New("invalid native work export cursor")
	}
	out := &WorkExport{cursor: cursor, policy: q.options.Policy, fence: q.options.Policy.WriteFence()}
	for node, backend := range q.backends {
		owned, ok := backend.(*SpinePageBackend)
		if !ok {
			out.Close()
			return nil, errors.New("work export requires native shard ownership")
		}
		view, err := owned.Store.acquireView()
		if err != nil {
			out.Close()
			return nil, err
		}
		out.shards = append(out.shards, workExportShard{store: owned.Store, view: view, pageID: q.owners[node].pageID})
		if view.RoutingRecords != 0 {
			out.Close()
			return nil, errors.New("drain durable discovery routing before exporting native work")
		}
	}
	if err := out.valid(ctx); err != nil {
		out.Close()
		return nil, err
	}
	return out, nil
}

func (s *WorkExport) valid(ctx context.Context) error {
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
		// Deliveries and completions can change without advancing Next. A
		// sequence-only fence would mix outbox/retry and pending generations.
		if shard.store.view.Load() != shard.view {
			return errors.New("native work source changed during export")
		}
	}
	return nil
}

// Next examines at most limit physical slots, including completed slots. An
// empty nonterminal page is progress, not exhaustion. Returned metadata is
// additionally bounded to 8 MiB per call; no history-sized collection is built.
func (s *WorkExport) Next(ctx context.Context, limit int) (rows []ExportedWork, cursor WorkExportCursor, done bool, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
		}
	}()
	if limit < 1 || limit > 128 {
		return nil, s.cursor, false, errors.New("work export batch must contain 1–128 slots")
	}
	if err = s.valid(ctx); err != nil {
		return nil, s.cursor, false, err
	}
	next := s.cursor
	bytes := 0
	for examined := 0; examined < limit && next.Shard < len(s.shards); {
		shard := s.shards[next.Shard]
		var row ExportedWork
		var consumed bool
		if next.Failed {
			row, consumed, err = s.failed(ctx, shard, &next)
		} else {
			row, consumed, err = s.pending(ctx, shard, &next)
		}
		if err != nil {
			return nil, s.cursor, false, err
		}
		if !consumed {
			continue
		}
		examined++
		if row.Work.URL != "" {
			clean, drop, changed, e := cleanStoredRequest(row.StoredRequest, func(uri string) bool { return pageBlockedURL(s.policy, uri) })
			if e != nil {
				return nil, s.cursor, false, e
			}
			if drop || changed {
				return nil, s.cursor, false, errors.New("protected native work requires cleanup before export")
			}
			row.StoredRequest = clean
			encoded, e := json.Marshal(row)
			if e != nil {
				return nil, s.cursor, false, e
			}
			if len(encoded) > maximumPageEventBytes+4096 {
				return nil, s.cursor, false, errors.New("native export record exceeds metadata bound")
			}
			bytes += len(encoded)
			rows = append(rows, row)
		}
		if bytes >= 4<<20 { // One additional record is at most 4 MiB.
			break
		}
	}
	if err = s.valid(ctx); err != nil {
		return nil, s.cursor, false, err
	}
	s.cursor = next
	return rows, next, next.Shard == len(s.shards), nil
}

func (s *WorkExport) pending(ctx context.Context, shard workExportShard, cursor *WorkExportCursor) (ExportedWork, bool, error) {
	it := shard.view.Pages.Root().Iterator()
	it.SeekLowerBound(spineKey('h', cursor.Sequence))
	_, value, ok := it.Next()
	if !ok {
		cursor.Sequence, cursor.Slot, cursor.Failed = 0, 0, true
		return ExportedWork{}, false, nil
	}
	page := value.(SpinePage)
	slot := 0
	if page.Sequence == cursor.Sequence {
		slot = cursor.Slot
	}
	if slot >= page.Count {
		cursor.Sequence, cursor.Slot = page.Sequence+1, 0
		return ExportedWork{}, true, nil
	}
	cursor.Sequence, cursor.Slot = page.Sequence, slot+1
	if pageSlotDone(page.Completed, slot) {
		return ExportedWork{}, true, nil
	}
	if s.frame == nil || s.frameShard != cursor.Shard || s.frameSequence != page.Sequence {
		raw, closer, err := shard.view.reader.Get(spineKey('p', page.Sequence))
		if err != nil {
			return ExportedWork{}, false, err
		}
		work, err := decodePage(raw)
		closer.Close()
		if err != nil {
			return ExportedWork{}, false, err
		}
		s.frame, s.frameShard, s.frameSequence = work, cursor.Shard, page.Sequence
	}
	work := s.frame
	if len(work) != page.Count || slot >= len(work) {
		return ExportedWork{}, false, errors.New("native export page count mismatch")
	}
	w, err := pageWork(PageEvent{Sequence: int64(page.Sequence), Work: work}, slot, shard.pageID)
	if err != nil {
		return ExportedWork{}, false, err
	}
	row := ExportedWork{StoredRequest: StoredRequest{Work: w}, Shard: cursor.Shard, Sequence: page.Sequence, Slot: slot}
	raw, closer, err := shard.view.reader.Get(spineDeliveryKey(page.Sequence, slot))
	if errors.Is(err, pebble.ErrNotFound) {
		return row, true, nil
	}
	if err != nil {
		return ExportedWork{}, false, err
	}
	var delivery PageDeliveryState
	if len(raw) > maximumPageEventBytes {
		err = errors.New("native export outbox exceeds metadata bound")
	} else {
		err = json.Unmarshal(raw, &delivery)
	}
	closer.Close()
	if err != nil {
		return ExportedWork{}, false, err
	}
	row.Work.MessageID = delivery.MessageID
	row.Work.QueueAttempts = max(row.Work.QueueAttempts, delivery.Attempts)
	if delivery.LastError != "" {
		row.Work.LastError = delivery.LastError
	}
	row.Saved, row.Outputs = delivery.Saved, delivery.Outputs
	row.Dispatched = delivery.Dispatched
	return row, true, ctx.Err()
}

func (s *WorkExport) failed(ctx context.Context, shard workExportShard, cursor *WorkExportCursor) (ExportedWork, bool, error) {
	lower := spineSlotKey('f', int64(cursor.Sequence), cursor.Slot)
	it, err := shard.view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: spineKey('f', 1<<56)})
	if err != nil {
		return ExportedWork{}, false, err
	}
	defer it.Close()
	if !it.First() {
		if err := it.Error(); err != nil {
			return ExportedWork{}, false, err
		}
		cursor.Shard++
		cursor.Sequence, cursor.Slot, cursor.Failed = 0, 0, false
		return ExportedWork{}, false, nil
	}
	key := it.Key()
	if len(key) != 10 || key[9] >= 128 || len(it.Value()) > maximumPageEventBytes {
		return ExportedWork{}, false, errors.New("invalid native failed export record")
	}
	var failed spineFailed
	if err = json.Unmarshal(it.Value(), &failed); err != nil {
		return ExportedWork{}, false, err
	}
	seq, slot := binary.BigEndian.Uint64(key[1:9]), int(key[9])
	cursor.Sequence, cursor.Slot = seq, slot+1
	row := ExportedWork{StoredRequest: StoredRequest{Work: failed.Work, Outputs: failed.Outputs, Saved: failed.Saved}, Shard: cursor.Shard, Sequence: seq, Slot: slot, Failed: true}
	row.Work.MessageID = failed.MessageID
	if row.Work.RequestID == "" {
		// pageWork derives the input request identity from its durable message
		// identity when the original immutable page had no explicit request ID.
		row.Work.RequestID = failed.MessageID
	}
	row.Work.QueueAttempts = max(row.Work.QueueAttempts, failed.Attempts)
	return row, true, ctx.Err()
}

func (s *WorkExport) Close() error {
	if !s.closed {
		s.closed = true
		s.frame = nil
		for _, shard := range s.shards {
			shard.view.reader.release()
		}
	}
	return nil
}
