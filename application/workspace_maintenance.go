package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"time"
)

type MaintenanceProgress struct {
	OriginRestore           *OriginRestoreProgress `json:"origin_restore,omitempty"`
	DetectorCursor          string                 `json:"detector_cursor,omitempty"`
	DetectorsComplete       bool                   `json:"detectors_complete,omitempty"`
	DetectorRecords         int64                  `json:"detector_records,omitempty"`
	DetectorInvalidated     int64                  `json:"detector_invalidated,omitempty"`
	ClassificationCursor    int64                  `json:"classification_cursor,omitempty"`
	ClassificationsComplete bool                   `json:"classifications_complete,omitempty"`
	ClassificationRecords   int64                  `json:"classification_records,omitempty"`
	ClassificationChanges   int64                  `json:"classification_changes,omitempty"`
	RevisitCursor           string                 `json:"revisit_cursor,omitempty"`
	RevisitsComplete        bool                   `json:"revisits_complete,omitempty"`
	RevisitRecords          int64                  `json:"revisit_records,omitempty"`
	OriginMigrationVersion  int                    `json:"origin_migration_version,omitempty"`
	DeliveriesPrepared      bool                   `json:"deliveries_prepared,omitempty"`
	TrapCursor              string                 `json:"trap_cursor,omitempty"`
	TrapsComplete           bool                   `json:"traps_complete,omitempty"`
	ReportsPrepared         bool                   `json:"reports_prepared,omitempty"`
	RecordParityComplete    bool                   `json:"record_parity_complete"`
	DestinationsTotal       int64                  `json:"destinations_total"`
	DestinationsComplete    int64                  `json:"destinations_complete"`
	ConfigurationSHA256     string                 `json:"configuration_sha256,omitempty"`
	ShadowRecords           int64                  `json:"shadow_records"`
	ShadowComplete          bool                   `json:"shadow_complete"`
	BaselineAnalysisSHA256  string                 `json:"baseline_analysis_sha256,omitempty"`
	EvidenceAnalysisSHA256  string                 `json:"evidence_analysis_sha256,omitempty"`
	TextOutputs             int64                  `json:"text_outputs"`
	NgramOutputs            int64                  `json:"ngram_outputs"`
	Evaluable               int64                  `json:"evaluable"`
	SourceIndex             int                    `json:"source_index"`
	Sources                 int                    `json:"sources"`
	SourceSet               string                 `json:"source_set,omitempty"`
	RulesDigest             string                 `json:"rules_digest,omitempty"`
	ReadComplete            bool                   `json:"read_complete"`
	LogicalSHA256           string                 `json:"logical_sha256,omitempty"`
	Kind                    string                 `json:"kind"`
	JobID                   string                 `json:"job_id"`
	RunID                   string                 `json:"run_id"`
	PolicyRevision          uint64                 `json:"policy_revision"`
	Phase                   string                 `json:"phase"`
	File                    string                 `json:"file"`
	Offset                  int64                  `json:"offset"`
	Limit                   int64                  `json:"limit"`
	Records                 int64                  `json:"records"`
	Blocked                 int64                  `json:"blocked"`
	Reviews                 int64                  `json:"reviews"`
	Oversized               int64                  `json:"oversized"`
	Unavailable             int64                  `json:"unavailable"`
	Candidates              int                    `json:"candidates"`
	GraphRevision           int64                  `json:"graph_revision"`
	Partial                 bool                   `json:"partial"`
	Complete                bool                   `json:"complete"`
}
type maintenanceRequest struct {
	Confirm           bool            `json:"confirm"`
	Preparation       string          `json:"preparation"`
	InventoryComplete bool            `json:"inventory_complete"`
	Copies            []TextCopyProof `json:"copies"`
	RunID             string          `json:"run_id"`
	Host              string          `json:"host"`
	ReviewDepth       int             `json:"review_depth"`
	CandidateLimit    int             `json:"candidate_limit"`
	Revision          uint64          `json:"revision"`
	ID                string          `json:"id"`
	Resume            string          `json:"resume"`
	OperationID       string          `json:"operation_id"`
	History           history.Options `json:"history"`
}

func (w *Workspace) handleMaintenance(ctx context.Context, r *CrawlRecord, slot *crawlSlot, action string, raw json.RawMessage) (interface{}, error) {
	if action == "storage_audit" {
		return nil, errAuditConsumer
	}
	req := maintenanceRequest{ReviewDepth: 2, CandidateLimit: 10000}
	if e := json.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	if action == "maintenance_cancel" {
		w.mu.Lock()
		defer w.mu.Unlock()
		if req.Revision != r.Revision {
			return nil, fmt.Errorf("crawl revision conflict")
		}
		if req.OperationID == "" {
			return nil, fmt.Errorf("operation ID required")
		}
		found := false
		for _, op := range r.Operations {
			if op.ID == req.OperationID && isMaintenance(op.Action) && (op.State == "running" || op.State == "accepted") {
				op.CancelRequested = true
				found = true
			}
		}
		if found {
			if cancel := w.repeatedJobs[r.ID]; cancel != nil {
				cancel()
			}
			if e := w.saveLocked(); e != nil {
				return nil, e
			}
		}
		return map[string]bool{"cancelled": found}, nil
	}
	if req.ReviewDepth < 0 || req.ReviewDepth > 3 || req.CandidateLimit < 1 || req.CandidateLimit > 10000 {
		return nil, fmt.Errorf("review depth must be 0–3 and candidates 1–10000")
	}
	if req.Host != "" {
		name, e := report.NormalizeHost(req.Host)
		if e != nil {
			return nil, e
		}
		req.Host = name
	}
	if e := req.History.Resolve(); e != nil {
		return nil, e
	}
	if req.ID == "" {
		req.ID = string(types.NewV4())
	}
	body, _ := json.Marshal(req)
	return w.acceptWorkflow(r, slot, action, req.Revision, req.ID, Operation{Input: body})
}
func isMaintenance(action string) bool {
	return action == "frontier_migrate" || action == "origin_migrate" || action == "origin_restore" || action == "text_remove" || action == "text_prepare" || action == "protection_reassess" || action == "history_convert" || action == "storage_reclaim" || action == "storage_audit"
}
func (w *Workspace) maintenanceContext(r *CrawlRecord, op *Operation) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(w.ctx)
	w.mu.Lock()
	if w.repeatedJobs == nil {
		w.repeatedJobs = map[string]context.CancelFunc{}
	}
	w.repeatedJobs[r.ID] = cancel
	if op.CancelRequested {
		cancel()
	}
	w.mu.Unlock()
	return ctx, func() { cancel(); w.mu.Lock(); delete(w.repeatedJobs, r.ID); w.mu.Unlock() }, nil
}
func (w *Workspace) maintenanceRun(r *CrawlRecord, id string) (CrawlRun, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := len(r.Runs) - 1; i >= 0; i-- {
		if id == "" || r.Runs[i].ID == id {
			return r.Runs[i], nil
		}
	}
	return CrawlRun{}, fmt.Errorf("run required")
}
func (w *Workspace) checkpointMaintenance(op *Operation, p MaintenanceProgress) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	copy := p
	op.Maintenance = &copy
	op.Updated = time.Now().Unix()
	return w.saveLocked()
}
func (w *Workspace) executeHistoryConvert(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req maintenanceRequest
	if e := json.Unmarshal(op.Input, &req); e != nil {
		return e
	}
	ctx, done, e := w.maintenanceContext(r, op)
	if e != nil {
		return e
	}
	defer done()
	run, e := w.maintenanceRun(r, req.RunID)
	if e != nil {
		return e
	}
	if run.State == "running" || run.State == "starting" {
		return fmt.Errorf("pause or stop the run before history conversion")
	}
	reportPath := savedRunReportPath(w.runRoot(r.ID, run.ID), run)
	p := MaintenanceProgress{Kind: "history_convert", JobID: op.ID, RunID: run.ID, Phase: "compressing"}
	if e = w.checkpointMaintenance(op, p); e != nil {
		return e
	}

	for {
		if e = w.protection.CleanupFailure(); e != nil {
			return e
		}
		w.mu.Lock()
		importing := w.reportImports[reportPath]
		w.mu.Unlock()
		if !importing && !w.protection.HasUnfinished() {
			break
		}
		p.Phase = "waiting_for_indexing_or_cleanup"
		if e = w.checkpointMaintenance(op, p); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	p.Phase = "compressing"
	slot.mu.Lock()
	defer slot.mu.Unlock()
	last := time.Time{}
	var checkpointErr error
	progress := func(n int64) {
		p.Offset = n
		if time.Since(last) > time.Second {
			checkpointErr = w.checkpointMaintenance(op, p)
			last = time.Now()
		}
	}
	options := req.History
	options.BeforeCommit = func() error {
		if checkpointErr != nil {
			return checkpointErr
		}
		return ctx.Err()
	}
	if slot.supervisor != nil && slot.supervisor.runID == run.ID && slot.supervisor.control != nil {
		c := slot.supervisor.control
		c.storageMu.RLock()
		defer c.storageMu.RUnlock()
		c.mu.Lock()
		prepared := c.prepared
		c.mu.Unlock()
		if prepared != nil {
			converted := 0
			for _, definition := range historyOutputWorkers(prepared.app) {
				manager := prepared.workers[definition.Name]
				converter, ok := manager.(interface {
					ConvertHistory(context.Context, history.Options, func(int64)) error
				})
				if !ok {
					return fmt.Errorf("result sink does not support history conversion")
				}
				p.File = definition.Name
				p.Offset = 0
				if e = converter.ConvertHistory(ctx, options, progress); e != nil {
					return e
				}
				converted++
				p.SourceIndex = converted
			}
			if converted > 0 {
				p.Sources = converted
				p.Complete = true
				p.Phase = "completed"
				return w.checkpointMaintenance(op, p)
			}
		}
	}
	paths, e := resultPaths(run, w.runRoot(r.ID, run.ID))
	if e != nil {
		return e
	}
	if len(paths) == 0 {
		return fmt.Errorf("history conversion requires a supported JSONL sink")
	}
	p.Sources = len(paths)
	fence := w.protection.WriteFence()
	options.BeforeCommit = func() error {
		if checkpointErr != nil {
			return checkpointErr
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		return fence()
	}
	for index, path := range paths {
		p.File = path
		p.Offset = 0
		p.SourceIndex = index
		if e = w.protection.GuardMany(nil, func() error { return history.Convert(ctx, path, options, progress) }); e != nil {
			return e
		}
		p.SourceIndex = index + 1
	}
	p.Complete = true
	p.Phase = "completed"
	return w.checkpointMaintenance(op, p)
}
