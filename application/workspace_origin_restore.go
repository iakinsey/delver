package application

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/iakinsey/delver/frontier"
)

// Track format transitions under the existing registry mutex. Independent
// crawls need not wait for another crawl's migration. The epoch prevents a
// compatibility scan racing a new migration from removing its registry fence.
func (w *Workspace) acquireOriginFormat(ctx context.Context) (func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.originFormatEpoch == ^uint64(0) {
		return nil, fmt.Errorf("workspace format epoch exhausted")
	}
	w.originFormatEpoch++
	w.originFormatActive++
	var once sync.Once
	return func() { once.Do(func() { w.mu.Lock(); w.originFormatActive--; w.mu.Unlock() }) }, nil
}

func (w *Workspace) requireOriginRestoreSettled(r *CrawlRecord, runID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, run := range r.Runs {
		if run.ID == runID {
			if run.State == "paused" || run.State == "stopped" || run.State == "completed" || run.State == "failed" {
				return nil
			}
			return fmt.Errorf("pause or stop the run before restoring the legacy frontier")
		}
	}
	return fmt.Errorf("run required")
}

func (w *Workspace) executeOriginRestore(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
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
	settled := func() error { return w.requireOriginRestoreSettled(r, run.ID) }
	if err := settled(); err != nil {
		return err
	}
	if run.FrontierBackend == OriginFrontierBackend {
		return w.executeNativeOriginRestore(ctx, r, slot, op, req, run)
	}
	progress := MaintenanceProgress{Kind: "origin_restore", JobID: op.ID, RunID: run.ID, Phase: "restoring"}
	if err := w.checkpointMaintenance(op, progress); err != nil {
		return err
	}
	last := time.Time{}
	for {
		var state frontier.OriginCatalogMigration
		if err := w.withFrontierChunk(ctx, r, slot, run.ID, func(store *frontier.Store) error {
			var err error
			state, err = store.RestoreLegacyOriginCatalog(ctx, 128, settled)
			return err
		}); err != nil {
			return err
		}
		progress.Phase, progress.Records = state.RestorePhase, state.RestoreRecords
		if state.Version == 0 {
			break
		}
		if time.Since(last) >= time.Second {
			if err := w.checkpointMaintenance(op, progress); err != nil {
				return err
			}
			last = time.Now()
		}
	}
	release()
	if err := w.restoreOriginRegistryIfCompatible(ctx); err != nil {
		return err
	}
	progress.Phase, progress.Complete = "completed", true
	return w.checkpointMaintenance(op, progress)
}

// The format epoch detects migrations starting during this check. Never replace
// the registry with its pre-migration backup:
// current configuration, operations and run checkpoints must survive rollback.
func (w *Workspace) restoreOriginRegistryIfCompatible(ctx context.Context) error {
	type target struct {
		record *CrawlRecord
		slot   *crawlSlot
		run    CrawlRun
	}
	w.mu.Lock()
	if w.originFormatActive != 0 {
		w.mu.Unlock()
		return nil
	}
	epoch := w.originFormatEpoch
	if w.registryVersion <= 3 {
		w.mu.Unlock()
		return nil
	}
	if w.registryVersion == 5 || w.registryVersion == 6 || w.registryVersion == 7 || w.registryVersion == 8 {
		// Clock checkpoints independently require schema 5. Restoring the
		// legacy indexes does not remove that requirement, and schema 5
		// already fences binaries that cannot read origin catalog metadata.
		// Schema 6 also records native frontier history and retention controls;
		// a completed reverse projection does not authorize discarding those.
		// Keep the newer clock format instead of failing a valid restoration
		// or downgrading past the elapsed-time durability fence.
		w.mu.Unlock()
		return nil
	}
	if w.registryVersion != 4 {
		w.mu.Unlock()
		return fmt.Errorf("workspace has an unsupported newer format")
	}
	targets := []target{}
	for id, r := range w.records {
		for _, run := range r.Runs {
			targets = append(targets, target{r, w.slots[id], run})
		}
	}
	w.mu.Unlock()
	for _, item := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		app, err := prepareRunPipeline(w.runRoot(item.record.ID, item.run.ID), item.run)
		if err != nil {
			return err
		}
		exists := false
		for _, resource := range app.Resources {
			if resource.Type == "frontier_store" {
				var params frontier.StoreParams
				if err := json.Unmarshal(resource.Parameters, &params); err != nil {
					return err
				}
				if _, err := os.Stat(filepath.Join(params.Path, "MANIFEST")); err == nil {
					exists = true
				} else if !os.IsNotExist(err) {
					return err
				}
			}
		}
		if !exists {
			continue
		}
		present := false
		if err := w.withFrontierChunk(ctx, item.record, item.slot, item.run.ID, func(store *frontier.Store) error {
			state, err := store.OriginCatalogStatus(ctx)
			present = state.Version != 0
			return err
		}); err != nil {
			return err
		}
		if present {
			return nil
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.originFormatEpoch != epoch || w.originFormatActive != 0 {
		return nil
	}
	w.registryVersion = 3
	if err := w.saveLocked(); err != nil {
		w.registryVersion = 4
		return err
	}
	return nil
}
