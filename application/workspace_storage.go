package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func (w *Workspace) executeStorageReclaim(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req maintenanceRequest
	if e := json.Unmarshal(op.Input, &req); e != nil {
		return e
	}
	ctx, done, e := w.maintenanceContext(r, op)
	if e != nil {
		return e
	}
	defer done()
	slot.mu.Lock()
	defer slot.mu.Unlock()
	p := MaintenanceProgress{Kind: "storage_reclaim", JobID: op.ID, RunID: req.RunID, Phase: "reclaiming"}
	if e = w.checkpointMaintenance(op, p); e != nil {
		return e
	}
	run, e := w.maintenanceRun(r, req.RunID)
	if e != nil {
		return e
	}
	if run.FrontierBackend == OriginFrontierBackend {
		_, present, err := nativeLegacyStoragePath(w.runRoot(r.ID, run.ID), run)
		if err != nil {
			return err
		}
		if !present {
			p.RunID, p.Phase, p.Complete = run.ID, "no_legacy_storage", true
			return w.checkpointMaintenance(op, p)
		}
	}
	handled, e := w.withOriginResource(ctx, r, slot, req.RunID, "origin_backlog", "legacy_frontier", func(owner interface{}, run CrawlRun) error {
		reclaimer, ok := owner.(interface {
			ReclaimLegacy(context.Context) (frontier.ReclamationStats, bool, error)
		})
		if !ok {
			return fmt.Errorf("legacy backlog does not support storage reclamation")
		}
		stats, present, err := reclaimer.ReclaimLegacy(ctx)
		if err != nil {
			return err
		}
		p.RunID, p.Records, p.Offset = run.ID, stats.Files, stats.ReclaimedBytes
		p.Phase, p.Complete = "completed", true
		if !present {
			p.Phase = "no_legacy_storage"
		}
		return nil
	})
	if handled {
		if e != nil {
			return e
		}
		return w.checkpointMaintenance(op, p)
	}
	e = w.withRepeatedStore(ctx, r, slot, req.RunID, func(s *frontier.Store, _ *report.Store, run CrawlRun) error {
		p.RunID = run.ID
		before := s.ReclamationStats()
		if e := s.Reclaim(ctx); e != nil {
			return e
		}
		after := s.ReclamationStats()
		p.Records = after.Files - before.Files
		p.Offset = after.ReclaimedBytes - before.ReclaimedBytes
		p.Complete = true
		p.Phase = "completed"
		return nil
	})
	if e != nil {
		return e
	}
	return w.checkpointMaintenance(op, p)
}

// Storage audit streaming is implemented by StreamStorageAudit below; ordinary
// operation requests cannot start an audit without an attached consumer.
var errAuditConsumer = fmt.Errorf("storage audit requires its streaming export endpoint")

func (w *Workspace) storageStatus(ctx context.Context, r *CrawlRecord, slot *crawlSlot, runID string) (interface{}, error) {
	run, e := w.maintenanceRun(r, runID)
	if e != nil {
		return nil, e
	}
	if run.FrontierBackend == OriginFrontierBackend {
		root := w.runRoot(r.ID, run.ID)
		usage, err := inspectOriginFrontierFiles(ctx, filepath.Join(root, "origin-frontier"))
		if err != nil {
			return nil, err
		}
		status := usage.(map[string]interface{})
		path, configured, err := nativeLegacyStoragePath(root, run)
		if err != nil {
			return nil, err
		}
		legacy := map[string]interface{}{"present": false}
		if configured {
			if _, err := os.Stat(filepath.Join(path, "MANIFEST")); err == nil {
				disk, err := frontier.InspectFiles(path)
				if err != nil {
					return nil, err
				}
				legacy["present"], legacy["disk"] = true, disk
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		status["legacy_storage"] = legacy
		return status, nil
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.supervisor != nil && slot.supervisor.runID == run.ID && slot.supervisor.control != nil {
		c := slot.supervisor.control
		c.storageMu.RLock()
		defer c.storageMu.RUnlock()
		c.mu.Lock()
		prepared := c.prepared
		c.mu.Unlock()
		if prepared != nil {
			for _, res := range prepared.resources {
				if store, ok := res.(*frontier.Store); ok {
					usage, e := frontier.InspectFiles(store.Path())
					if e != nil {
						return nil, e
					}
					return map[string]interface{}{"disk": usage, "reclamation": store.ReclamationStats()}, nil
				}
			}
		}
	}
	app, e := prepareRunPipeline(w.runRoot(r.ID, run.ID), run)
	if e != nil {
		return nil, e
	}
	for _, res := range app.Resources {
		if res.Type == "frontier_store" {
			var params frontier.StoreParams
			if e = json.Unmarshal(res.Parameters, &params); e != nil {
				return nil, e
			}
			usage, e := frontier.InspectFiles(params.Path)
			return map[string]interface{}{"disk": usage, "reclamation": frontier.ReclamationStats{}}, e
		}
	}
	return nil, fmt.Errorf("frontier store required")
}

// The resident engine compacts automatically. Value-log controls and explicit
// GC continue to apply to the retained Badger handoff source, when present.
func nativeLegacyStoragePath(root string, run CrawlRun) (string, bool, error) {
	if run.Expert == nil {
		return filepath.Join(root, "frontier"), true, nil
	}
	app := *run.Expert
	if !run.Legacy {
		app = relocatePipeline(app, root)
	}
	for _, resource := range app.Resources {
		if resource.Name == "legacy_frontier" && resource.Type == "origin_backlog" {
			var params struct{ Path string }
			if err := json.Unmarshal(resource.Parameters, &params); err != nil {
				return "", false, err
			}
			if params.Path == "" {
				return "", false, fmt.Errorf("legacy backlog path required")
			}
			return params.Path, true, nil
		}
	}
	return "", false, nil
}

// Read file metadata without opening the shards or their report receiver.
// Pebble has no Badger value-log discard estimates; omit those fields rather
// than displaying fabricated zero values. Symlinks are never followed.
func inspectOriginFrontierFiles(ctx context.Context, root string) (interface{}, error) {
	var bytes, allocated int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && path != root {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			return nil
		} // concurrent compaction retired it
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		bytes += info.Size()
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			allocated += stat.Blocks * 512
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"backend": OriginFrontierBackend, "disk": map[string]int64{"bytes": bytes, "allocated_bytes": allocated}}, nil
}
