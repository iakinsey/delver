package originfrontier

import (
	"context"
	"path/filepath"
)

// OpenNativeQueue reopens only native physical shards. Pending work lives in
// their databases; bounded resident caches are disposable and rebuilt by origin.
func OpenNativeQueue(ctx context.Context, root string, options ReadyQueueOptions) (*ReadyQueue, error) {
	return openNativeQueue(ctx, root, options, nil)
}

// OpenNativeCaptureQueue overlays only initial capture fingerprints for controlled comparisons.
func OpenNativeCaptureQueue(ctx context.Context, root string, options ReadyQueueOptions, history []*Core) (*ReadyQueue, error) {
	options.CaptureDerived = true
	return openNativeQueue(ctx, root, options, history)
}
func openNativeQueue(ctx context.Context, root string, options ReadyQueueOptions, history []*Core) (*ReadyQueue, error) {
	layout, err := ReadLayout(filepath.Join(root, "ownership.json"))
	if err != nil {
		return nil, err
	}
	if history != nil && len(history) != len(layout.Shards) {
		return nil, ErrFenced
	}
	if options.HistoryBytes == 0 {
		options.HistoryBytes = 64 << 20
	}
	if history != nil {
		for _, c := range history {
			if err := c.BoundHistory(options.HistoryBytes / len(history)); err != nil {
				return nil, err
			}
		}
	}
	stores := make([]*OriginStore, len(layout.Shards))
	cores := make([]*Core, len(stores))
	success := false
	defer func() {
		if !success {
			for _, s := range stores {
				if s != nil {
					_ = s.Close()
				}
			}
		}
	}()
	for i, physical := range layout.Shards {
		stores[i], err = OpenOriginStore(ctx, physical.Path, physical.Token, layout.Buckets(i), layout.CacheMiB/len(stores), options.Policy)
		if err != nil {
			return nil, err
		}
		cores[i] = NewCore()
		if history != nil {
			cores[i].history = history[i].history
			cores[i].seen = history[i].seen
			cores[i].known = history[i].known
		}
	}
	options.Stores = originLedgers(stores)
	options.Layout = &layout
	options.CloseStores = true
	options.MaxPending = min(options.MaxPending, 4096)
	if options.HistoryBytes == 0 {
		options.HistoryBytes = 64 << 20
	}
	q, err := NewReadyQueueRAM(cores, options)
	if err != nil {
		return nil, err
	}
	success = true
	return q, nil
}
