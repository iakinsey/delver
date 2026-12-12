package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// OpenSpineQueue opens authoritative shard state without an external input
// capture. Cold history is not loaded into the active scheduling heads.
func OpenSpineQueue(ctx context.Context, root string, options ReadyQueueOptions, shards int) (*PagedQueue, error) {
	if shards != 1 && shards != 2 && shards != 4 && shards != 8 {
		return nil, errors.New("supported spine shard count required")
	}
	cores := make([]*Core, shards)
	for i := range cores {
		cores[i] = NewCore()
	}
	return openSpineQueue(ctx, root, options, cores, false)
}

// OpenSpineCaptureQueue imports an isolated capture. Its immutable input copies
// remain separate cleanup obligations; production opens use OpenSpineQueue.
func OpenSpineCaptureQueue(ctx context.Context, root string, options ReadyQueueOptions, history []*Core) (*PagedQueue, error) {
	return openSpineQueue(ctx, root, options, history, true)
}

// OpenSpineArchiveQueue opens only a manifest-backed retired resource. It never
// binds SQL accounting or starts worker deliveries. Cleanup owns this resource.
func OpenSpineArchiveQueue(ctx context.Context, root string, options ReadyQueueOptions, shards int) (*PagedQueue, error) {
	if shards != 1 && shards != 2 && shards != 4 && shards != 8 {
		return nil, errors.New("supported archive shard count required")
	}
	cores := make([]*Core, shards)
	for n := range cores {
		cores[n] = NewCore()
	}
	return openSpineQueue(ctx, root, options, cores, false, true)
}

func openSpineQueue(ctx context.Context, root string, options ReadyQueueOptions, history []*Core, captureDerived bool, archiveMode ...bool) (*PagedQueue, error) {
	if options.Lifecycle != nil {
		if err := options.Lifecycle.Validate(); err != nil {
			return nil, err
		}
		if !options.NativeSourceRouting || !options.NativeURLAccounting {
			return nil, errors.New("lifecycle requires native source routing and URL accounting")
		}
	}
	if options.CacheBudgetMB != 0 && (options.CacheBudgetMB < 16 || options.CacheBudgetMB > 1024) {
		return nil, errors.New("request queue cache must be between 16 and 1024 MiB")
	}
	if len(history) != 1 && len(history) != 2 && len(history) != 4 && len(history) != 8 {
		return nil, errors.New("supported spine shard count required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	archived := len(archiveMode) > 0 && archiveMode[0]
	markerRaw, markerErr := os.ReadFile(filepath.Join(root, "retirement.json"))
	if markerErr == nil {
		var marker closedArchiveMarker
		if len(markerRaw) > 1<<20 || json.Unmarshal(markerRaw, &marker) != nil || marker.Target != root || marker.Layout.Validate() != nil {
			return nil, errors.New("incomplete frontier retirement; resume its workspace operation")
		}
		if !archived {
			return nil, errors.New("retired frontier cannot accept worker deliveries")
		}
	} else if !os.IsNotExist(markerErr) {
		return nil, markerErr
	} else if archived {
		return nil, errors.New("retired frontier ownership marker required")
	}
	manifest := filepath.Join(root, "ownership.json")
	layout, err := ReadLayout(manifest)
	if errors.Is(err, os.ErrNotExist) {
		layout, err = NewLayout(root, len(history))
		if err == nil {
			for i := range layout.Shards {
				layout.Shards[i].Path = filepath.Join(root, layout.Shards[i].ID+".pebble")
			}
			err = WriteLayout(manifest, layout)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(layout.Shards) != len(history) {
		return nil, ErrFenced
	}
	previousCache := layout.CacheMiB
	if options.CacheBudgetMB != 0 {
		layout.CacheMiB = options.CacheBudgetMB
	}
	stores := make([]*SpineStore, len(history))
	backends := make([]pageBackend, len(history))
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
		stores[i], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(i), layout.ShardCacheMiB(i), options.Policy)
		if err != nil {
			return nil, err
		}

		backends[i] = &SpinePageBackend{Store: stores[i]}
		if archived {
			if err = stores[i].detachArchiveProjection(ctx); err != nil {
				return nil, err
			}
		}
	}
	// Omitted native options mean resume the persisted policy. Explicit zero
	// limits/durations remain the way to disable a previously enabled setting.
	// Never infer one shard's settings over an interrupted mixed configuration.
	if options.Retry == nil {
		missing := false
		for _, store := range stores {
			saved := store.httpRetryPolicy.Load()
			if saved == nil {
				missing = true
				continue
			}
			if options.Retry == nil {
				copy := *saved
				options.Retry = &copy
			} else if *options.Retry != *saved {
				return nil, errors.New("inconsistent native HTTP retry policies; explicit configuration required")
			}
		}
		if missing && options.Retry != nil {
			return nil, errors.New("incomplete native HTTP retry configuration; explicit configuration required")
		}
	}
	if options.Lifecycle == nil {
		missing := false
		for _, store := range stores {
			saved := store.lifecyclePolicy.Load()
			if saved == nil {
				missing = true
				continue
			}
			if options.Lifecycle == nil {
				copy := *saved
				options.Lifecycle = &copy
			} else if *options.Lifecycle != *saved {
				return nil, errors.New("inconsistent native lifecycle policies; explicit configuration required")
			}
		}
		if missing && options.Lifecycle != nil {
			return nil, errors.New("incomplete native lifecycle configuration; explicit configuration required")
		}
	}
	if options.Lifecycle != nil && (!options.NativeSourceRouting || !options.NativeURLAccounting) {
		return nil, errors.New("lifecycle requires native source routing and URL accounting")
	}

	for i := range stores {
		if options.Lifecycle != nil {
			if err = stores[i].ConfigureLifecycle(ctx, *options.Lifecycle); err != nil {
				return nil, err
			}
		}
		if options.Retry != nil {
			if err = stores[i].ConfigureHTTPRetries(ctx, *options.Retry); err != nil {
				return nil, err
			}
		}
	}

	// Publish a changed allocation only after every database lock and owner
	// token has been acquired. A competing failed opener cannot alter it.
	if layout.CacheMiB != previousCache {
		if layout.Revision == ^uint64(0) {
			return nil, errors.New("frontier ownership revision exhausted")
		}
		layout.Revision++
		if err = WriteLayout(manifest, layout); err != nil {
			return nil, err
		}
	}
	marker := filepath.Join(root, "pages-ready")
	if _, err = os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		done := make(chan error, len(stores))
		for i, store := range stores {
			go func(i int, store *SpineStore) {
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
		file, e := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, e
		}
		_, e = file.WriteString("spine-capture-import-complete\n")
		if e == nil {
			e = file.Sync()
		}
		e = errors.Join(e, file.Close())
		if e != nil {
			return nil, e
		}
		dir, e := os.Open(root)
		if e != nil {
			return nil, e
		}
		e = dir.Sync()
		e = errors.Join(e, dir.Close())
		if e != nil {
			return nil, e
		}
	} else if err != nil {
		return nil, err
	}
	if options.HistoryBytes == 0 {
		options.HistoryBytes = 64 << 20
	}
	cores := make([]*Core, len(history))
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
	options.CaptureDerived = captureDerived
	q, err := newBackendPagedQueue(cores, backends, options)
	if err != nil {
		return nil, err
	}
	success = true
	return q, nil
}
