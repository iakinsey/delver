package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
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
