package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"os"
	"path/filepath"
	"time"
)

// Only Workspace can fence the saved registry. Resource constructors do not
// choose a format independently of their owner or rewrite saved configuration.
type originInitializationKey struct{}
type originInitializer func(context.Context, *frontier.Store) error

func (w *Workspace) initializeEmptyOriginCatalog(ctx context.Context, store *frontier.Store) error {
	empty, err := store.EmptyForOriginInitialization(ctx)
	if err != nil || !empty {
		return err
	}
	release, err := w.acquireOriginFormat(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := w.fenceOriginCatalogFormat(); err != nil {
		return err
	}
	state, err := store.PrepareOriginCatalog(ctx, 128)
	if err != nil {
		return err
	}
	if state.Records != 0 || state.Phase != "ready" {
		return fmt.Errorf("existing frontier requires an explicit migration")
	}
	state, err = store.VerifyOriginCatalog(ctx, 128)
	if err != nil {
		return err
	}
	if !state.Verified {
		return fmt.Errorf("frontier initialization verification is incomplete")
	}
	if err := store.ActivateOriginCatalog(ctx, w.fenceOriginCatalogFormat); err != nil {
		return err
	}
	state, err = store.CompactOriginCatalog(ctx, 128)
	if err != nil {
		return err
	}
	if !state.Compacted {
		return fmt.Errorf("frontier initialization is incomplete")
	}
	return nil
}

// Fence before writing any origin catalog metadata. Earlier applications only
// accept registry formats through version three, so cannot resume into stale
// legacy indexes or run cleanup unaware of the new namespaces.
func (w *Workspace) fenceOriginCatalogFormat() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.registryVersion >= 4 {
		return nil
	}
	before, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	if err != nil {
		return err
	}
	name := fmt.Sprintf("crawls-v3-origin-%x.json", sha256.Sum256(before))
	if err := w.backupWorkspaceRegistry(before, name); err != nil {
		return err
	}
	previous := w.registryVersion
	w.registryVersion = 4
	if err := w.saveLocked(); err != nil {
		w.registryVersion = previous
		return err
	}
	return nil
}

// Borrow only for one bounded unit. Cleanup and crawl commands can acquire the
// slot between units; the existing storage lease prevents shutdown closing a
// borrowed live database. Closed runs use the ordinary resource preparation path.
func (w *Workspace) withFrontierChunk(ctx context.Context, r *CrawlRecord, slot *crawlSlot, runID string, fn func(*frontier.Store) error) error {
	slot.mu.Lock()
	if supervisor := slot.supervisor; supervisor != nil && supervisor.runID == runID {
		supervisor.mu.Lock()
		control := supervisor.control
		supervisor.mu.Unlock()
		if control != nil {
			control.storageMu.RLock()
			control.mu.Lock()
			var store *frontier.Store
			if control.prepared != nil {
				for _, resource := range control.prepared.resources {
					if f, ok := resource.(*frontier.Store); ok {
						store = f
						break
					}
				}
			}
			control.mu.Unlock()
			if store != nil {
				slot.mu.Unlock()
				defer control.storageMu.RUnlock()
				if err := ctx.Err(); err != nil {
					return err
				}
				return fn(store)
			}
			control.storageMu.RUnlock()
		}
	}
	defer slot.mu.Unlock()
	return w.withFrontierStore(ctx, r, slot, runID, func(store *frontier.Store, _ CrawlRun, _ string) error { return fn(store) })
}

func (w *Workspace) executeOriginMigration(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req maintenanceRequest
	if err := json.Unmarshal(op.Input, &req); err != nil {
		return err
	}
	ctx, done, err := w.maintenanceContext(r, op)
	if err != nil {
		return err
	}
	defer done()
	release, err := w.acquireOriginFormat(ctx)
	if err != nil {
		return err
	}
	defer release()
	run, err := w.maintenanceRun(r, req.RunID)
	if err != nil {
		return err
	}
	// The fence precedes even shadow writes: an older cleanup implementation
	// must not reopen a workspace containing namespaces it cannot delete.
	if err := w.fenceOriginCatalogFormat(); err != nil {
		return err
	}
	progress := MaintenanceProgress{Kind: "origin_migrate", JobID: op.ID, RunID: run.ID, Phase: "preparing"}
	if err := w.checkpointMaintenance(op, progress); err != nil {
		return err
	}
	last := time.Time{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var state frontier.OriginCatalogMigration
		err = w.withFrontierChunk(ctx, r, slot, run.ID, func(store *frontier.Store) error {
			var err error
			state, err = store.PrepareOriginCatalog(ctx, 128)
			if err != nil {
				return err
			}
			if state.Phase == "ready" {
				state, err = store.VerifyOriginCatalog(ctx, 128)
			}
			return err
		})
		if err != nil {
			return err
		}
		progress.Records = state.Records
		if state.Phase == "ready" {
			progress.Phase = "verifying"
			progress.Records = state.VerifyRecords
		}
		if state.Verified {
			break
		}
		if time.Since(last) >= time.Second {
			if err := w.checkpointMaintenance(op, progress); err != nil {
				return err
			}
			last = time.Now()
		}
	}
	progress.Phase = "activating"
	if err := w.checkpointMaintenance(op, progress); err != nil {
		return err
	}
	if err := w.withFrontierChunk(ctx, r, slot, run.ID, func(store *frontier.Store) error { return store.ActivateOriginCatalog(ctx, w.fenceOriginCatalogFormat) }); err != nil {
		return err
	}
	progress.Phase = "compacting"
	last = time.Time{}
	for {
		var state frontier.OriginCatalogMigration
		if err := w.withFrontierChunk(ctx, r, slot, run.ID, func(store *frontier.Store) error {
			var err error
			state, err = store.CompactOriginCatalog(ctx, 128)
			return err
		}); err != nil {
			return err
		}
		progress.Records = state.CompactRecords
		if state.Compacted {
			break
		}
		if time.Since(last) >= time.Second {
			if err := w.checkpointMaintenance(op, progress); err != nil {
				return err
			}
			last = time.Now()
		}
	}
	progress.Phase = "completed"
	progress.Complete = true
	return w.checkpointMaintenance(op, progress)
}
