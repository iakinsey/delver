package originfrontier

// Fresh-capture store screen only. This materializes the captured hot set into
// independent physical stores before timing begins. It deliberately rejects
// existing stores: cold refill and production startup/import are not complete.
import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func OpenStoredCaptureQueue(ctx context.Context, cores []*Core, root string, options ReadyQueueOptions) (*ReadyQueue, error) {
	return openStoredCaptureQueue(ctx, cores, root, options, false)
}
func OpenWorkbenchCaptureQueue(ctx context.Context, cores []*Core, root string, options ReadyQueueOptions) (*ReadyQueue, error) {
	return openStoredCaptureQueue(ctx, cores, root, options, true)
}
func openStoredCaptureQueue(ctx context.Context, cores []*Core, root string, options ReadyQueueOptions, workbench bool) (*ReadyQueue, error) {
	if len(cores) != 1 && len(cores) != 2 && len(cores) != 4 && len(cores) != 8 {
		return nil, errors.New("invalid physical shard count")
	}
	if len(options.Stores) != 0 {
		return nil, errors.New("stores already supplied")
	}
	stores := make([]*OriginStore, len(cores))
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
	results := make(chan error, len(cores))
	for i, core := range cores {
		go func(i int, core *Core) {
			results <- func() error {
				path := filepath.Join(root, fmt.Sprintf("shard-%d.sqlite", i))
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					return errors.New("capture store screen requires empty storage")
				}
				buckets := []int{}
				for b := 0; b < 4096; b++ {
					if b%len(cores) == i {
						buckets = append(buckets, b)
					}
				}
				store, err := OpenOriginStore(ctx, path, fmt.Sprintf("capture-owner-%d", i), buckets, 64/len(cores), options.Policy)
				if err != nil {
					return err
				}
				stores[i] = store
				rows := core.Snapshot()
				for start := 0; start < len(rows); start += 128 {
					stored, err := store.Offer(ctx, rows[start:min(start+128, len(rows))])
					if err != nil {
						return err
					}
					for _, w := range stored {
						entry := core.entries[w.ID]
						if entry == nil || entry.work.URL != w.URL {
							return errors.New("capture identity mismatch")
						}
						entry.work = w
					}
				}
				return nil
			}()
		}(i, core)
	}
	var importErr error
	for range cores {
		if err := <-results; err != nil && importErr == nil {
			importErr = err
		}
	}
	if importErr != nil {
		return nil, importErr
	}

	if workbench {
		layout, err := NewLayout(root, len(stores))
		if err != nil {
			return nil, err
		}
		for i, store := range stores {
			layout.Shards[i].Path = filepath.Join(root, fmt.Sprintf("shard-%d.sqlite", i))
			layout.Shards[i].Token = store.token
		}
		if err = WriteLayout(filepath.Join(root, "ownership.json"), layout); err != nil {
			return nil, err
		}
		options.Layout = &layout
		options.MaxPending = min(options.MaxPending, 4096)
		hot := make([]*Core, len(cores))
		for i, c := range cores {
			if options.HistoryBytes > 0 {
				if err := c.BoundHistory(options.HistoryBytes / len(cores)); err != nil {
					return nil, err
				}
			}
			hot[i] = NewCore()
			hot[i].history = c.history
			hot[i].seen = c.seen
			hot[i].known = c.known
		}
		cores = hot
	}
	options.Stores = originLedgers(stores)
	options.CloseStores = true
	options.CaptureDerived = true
	q, err := NewReadyQueueRAM(cores, options)
	if err != nil {
		return nil, err
	}
	success = true
	return q, nil
}
