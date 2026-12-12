package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// OpenPagedCaptureQueue is confined to the isolated executable. Captured
// pending work is imported once, in bounded synchronous page transactions.
// The ready marker is installed only after all owners finish. Interrupted
// initial imports replay stable event identities before workers can start.
func OpenPagedCaptureQueue(ctx context.Context, root string, options ReadyQueueOptions, history []*Core) (*PagedQueue, error) {
	if len(history) != 1 && len(history) != 2 && len(history) != 4 && len(history) != 8 {
		return nil, errors.New("supported page shard count required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	manifest := filepath.Join(root, "ownership.json")
	layout, err := ReadLayout(manifest)
	if errors.Is(err, os.ErrNotExist) {
		layout, err = NewLayout(root, len(history))
		if err == nil {
			err = WriteLayout(manifest, layout)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(layout.Shards) != len(history) {
		return nil, ErrFenced
	}
	stores := make([]*PageEvents, len(history))
	success := false
	defer func() {
		if !success {
			for _, store := range stores {
				if store != nil {
					store.Close()
				}
			}
		}
	}()
	for i, shard := range layout.Shards {
		stores[i], err = OpenPageEvents(ctx, shard.Path, shard.Token, layout.Buckets(i), layout.CacheMiB/len(stores), options.Policy)
		if err != nil {
			return nil, err
		}
	}
	if _, err = os.Stat(filepath.Join(root, "pages-ready")); errors.Is(err, os.ErrNotExist) {
		done := make(chan error, len(stores))
		for i, store := range stores {
			go func(i int, store *PageEvents) {
				rows := history[i].Snapshot()
				var err error
				for offset := 0; offset < len(rows); offset += 128 {
					if _, err = store.Append(ctx, fmt.Sprintf("capture-%d-%d", i, offset), rows[offset:min(offset+128, len(rows))]); err != nil {
						break
					}
				}
				done <- err
			}(i, store)
		}
		var failed error
		for range stores {
			failed = errors.Join(failed, <-done)
		}
		if failed != nil {
			return nil, failed
		}
		f, e := os.OpenFile(filepath.Join(root, "pages-ready"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return nil, e
		}
		_, e = f.WriteString("page-import-complete\n")
		if e == nil {
			e = f.Sync()
		}
		e = errors.Join(e, f.Close())
		if e != nil {
			return nil, e
		}
		directory, e := os.Open(root)
		if e != nil {
			return nil, e
		}
		e = directory.Sync()
		e = errors.Join(e, directory.Close())
		if e != nil {
			return nil, e
		}
	} else if err != nil {
		return nil, err
	}
	cores := make([]*Core, len(history))
	if options.HistoryBytes == 0 {
		options.HistoryBytes = 64 << 20
	}
	for i, old := range history {
		if err = old.BoundHistory(options.HistoryBytes / len(history)); err != nil {
			return nil, err
		}
		cores[i] = NewCore()
		cores[i].history = old.history
		cores[i].known = old.known
	}
	options.Layout = &layout
	options.MaxPending = min(options.MaxPending, 4096)
	options.CaptureDerived = true
	q, err := NewPagedQueue(cores, stores, options)
	if err != nil {
		return nil, err
	}
	success = true
	return q, nil
}
