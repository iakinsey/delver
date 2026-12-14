package application

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/report"
)

// This is operation progress, not a second frontier journal. A destination
// commits before the existing workspace operation advances its seek cursor.
type OriginRestoreProgress struct {
	Version                            int  `json:"version"`
	HistoryVerified                    bool `json:"history_verified"`
	Phase, Cursor                      string
	HashState                          []byte
	Known, Visited, ProjectionRevision int64
}
type nativeRestoreOwner interface {
	io.Closer
	PrepareLegacyWorkExport(context.Context) (uint64, error)
	PrepareLegacyLifecycleExport(context.Context) (uint64, error)
	ProjectReports(context.Context) (uint64, error)
	RestoreLegacyEvidence(context.Context, string, *frontier.MigrationSource, string, func(string, int64) error) error
	RestoreLegacyWork(context.Context, string, *frontier.MigrationSource, queue.Queue, string, bool, func(string, int64) error) error
	RestoreLegacyTerminals(context.Context, string, *frontier.MigrationSource, string, func(string, int64) error) error
	OpenURLReceiptSnapshotAfter(context.Context, []byte) (report.URLReceiptReader, error)
	ResolveSchedulingReceipts(context.Context, []report.URLReceipt) ([]string, error)
	Counts() (map[string]int64, error)
}

func (w *Workspace) executeNativeOriginRestore(ctx context.Context, r *CrawlRecord, slot *crawlSlot, op *Operation, req maintenanceRequest, run CrawlRun) error {
	if run.Definition.Strategy == "trap_survey" || run.Definition.Traps != nil && run.Definition.Traps.Enabled && run.Definition.Traps.Expanded.Enabled {
		return fmt.Errorf("disable expanded detection and select a legacy traversal before restoring the legacy backend")
	}
	release, err := w.holdProtectionCleanup(ctx)
	if err != nil {
		return err
	}
	defer release()
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if err = w.requireOriginRestoreSettled(r, run.ID); err != nil {
		return err
	}
	if run.Expert != nil {
		return fmt.Errorf("custom pipelines require explicit reverse projection")
	}
	root := w.runRoot(r.ID, run.ID)
	// The saved fence continues preventing worker startup. This operation
	// needs the resource definition while resuming its own paused conversion.
	preparation := run
	preparation.FrontierMigration = ""
	app, err := prepareRunPipeline(root, preparation)
	if err != nil {
		return err
	}
	app.Config.HTTPClient.Protection = w.protection
	definition, _ := json.Marshal(run.Definition)
	progress := MaintenanceProgress{Kind: "origin_restore", JobID: op.ID, RunID: run.ID, SourceSet: op.ID, RulesDigest: w.protection.DestinationDigest(), ConfigurationSHA256: fmt.Sprintf("%x", sha256.Sum256(definition)), OriginRestore: &OriginRestoreProgress{Version: 1, Phase: "routing"}}
	w.mu.Lock()
	if run.FrontierMigration != "" {
		prior := r.Operations[run.ID+":"+req.Resume]
		if prior == nil {
			prior = r.Operations[req.Resume]
		}
		if req.Resume != run.FrontierMigration || prior == nil || prior.Action != "origin_restore" || prior.Maintenance == nil || prior.Maintenance.OriginRestore == nil {
			w.mu.Unlock()
			return fmt.Errorf("resume operation %s to continue reverse projection", run.FrontierMigration)
		}
		old := prior.Maintenance
		if old.RulesDigest != progress.RulesDigest || old.ConfigurationSHA256 != progress.ConfigurationSHA256 {
			w.mu.Unlock()
			return fmt.Errorf("reverse projection policy or configuration changed")
		}
		progress = *old
		owned := *old.OriginRestore
		owned.HashState = append([]byte(nil), owned.HashState...)
		progress.OriginRestore = &owned
		progress.JobID = op.ID
	}
	if progress.OriginRestore.Version != 1 {
		w.mu.Unlock()
		return fmt.Errorf("unsupported reverse projection version")
	}
	if w.reportImports[app.Config.API.OperationsPath+".report.sqlite"] {
		w.mu.Unlock()
		return fmt.Errorf("report indexing is active")
	}
	completeHistory := false
	for _, prior := range r.Operations {
		if prior.Action == "frontier_migrate" && prior.State == "completed" && prior.Maintenance != nil && prior.Maintenance.RunID == run.ID && (prior.Maintenance.OriginMigrationVersion == 2 || prior.Maintenance.OriginMigrationVersion == 3 && prior.Maintenance.ClassificationsComplete) && prior.Maintenance.DetectorsComplete {
			completeHistory = true
			break
		}
	}
	index := -1
	for i := range r.Runs {
		if r.Runs[i].ID == run.ID {
			index = i
			break
		}
	}
	if index < 0 {
		w.mu.Unlock()
		return fmt.Errorf("run disappeared")
	}
	previous := r.Runs[index].FrontierMigration
	previousProgress := op.Maintenance
	r.Runs[index].FrontierMigration = op.ID
	initial := progress
	initialState := *progress.OriginRestore
	initialState.HashState = append([]byte(nil), initialState.HashState...)
	initial.OriginRestore = &initialState
	initial.Phase = "restoring " + initialState.Phase
	op.Maintenance = &initial
	if err = w.saveLocked(); err != nil {
		r.Runs[index].FrontierMigration = previous
		op.Maintenance = previousProgress
		w.mu.Unlock()
		return err
	}
	w.mu.Unlock()
	if slot.supervisor != nil {
		if err = slot.supervisor.Close(); err != nil {
			return err
		}
		slot.setSupervisor(nil)
	}
	var params frontier.StoreParams
	var native json.RawMessage
	var requests queue.CrawlQueueParams
	for _, resource := range app.Resources {
		switch resource.Type {
		case "origin_backlog":
			err = json.Unmarshal(resource.Parameters, &params)
		case "origin_frontier":
			native = resource.Parameters
		case "crawl_queue":
			if resource.Name == "legacy_requests" {
				err = json.Unmarshal(resource.Parameters, &requests)
			}
		}
		if err != nil {
			return err
		}
	}
	if params.Path == "" || requests.Path == "" || len(native) == 0 {
		return fmt.Errorf("reverse projection requires retained source and request queue")
	}
	if progress.OriginRestore.Phase == "retire native" || progress.OriginRestore.Phase == "activate" {
		return w.finishNativeOriginRestore(ctx, r, op, run, app.Config, native, &progress, index)
	}
	source, err := frontier.OpenMigrationDestination(params)
	if err != nil {
		return err
	}
	defer source.Close()
	source.SetProtection(w.protection)
	if !progress.OriginRestore.HistoryVerified && !completeHistory {
		present, e := source.HasRetiredDetectorState(ctx)
		if e != nil {
			return e
		}
		if present {
			return fmt.Errorf("complete detector-history migration required before reverse projection")
		}
	}
	if !progress.OriginRestore.HistoryVerified {
		progress.OriginRestore.HistoryVerified = true
		verified := progress
		owned := *progress.OriginRestore
		owned.HashState = append([]byte(nil), owned.HashState...)
		verified.OriginRestore = &owned
		if err = w.checkpointMaintenance(op, verified); err != nil {
			return err
		}
	}
	ledger, err := report.OpenForMaintenance(app.Config.API.OperationsPath+".report.sqlite", false)
	if err != nil {
		return err
	}
	defer ledger.Close()
	ledger.SetProtection(w.protection)
	registryMutex.RLock()
	factory := resourceFactories["origin_frontier"]
	registryMutex.RUnlock()
	if factory == nil {
		return fmt.Errorf("origin frontier constructor is not registered")
	}
	detached := progress.OriginRestore.Phase != "routing" && progress.OriginRestore.Phase != "lifecycle" && progress.OriginRestore.Phase != "reports"
	resource, err := factory(ctx, native, RuntimeDependencies{Reporter: ledger, Configuration: app.Config, FrontierRestore: detached})
	if err != nil {
		return err
	}
	owner, ok := resource.(nativeRestoreOwner)
	if !ok {
		if closer, ok := resource.(io.Closer); ok {
			closer.Close()
		}
		return fmt.Errorf("origin frontier does not declare complete reverse projection support")
	}
	defer owner.Close()
	destination, err := queue.NewCrawlQueue(requests)
	if err != nil {
		return err
	}
	defer destination.(io.Closer).Close()
	destination.(interface{ SetProtection(*protection.Policy) }).SetProtection(w.protection)
	state := progress.OriginRestore
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if w.protection.DestinationDigest() != progress.RulesDigest {
			return fmt.Errorf("protection changed during reverse projection")
		}
		return w.requireOriginRestoreSettled(r, run.ID)
	}
	checkpoint := func(cursor string, n int64) error {
		if err := check(); err != nil {
			return err
		}
		state.Cursor = cursor
		progress.Records += n
		progress.Phase = "restoring " + state.Phase
		// Operation readers run concurrently with this serialized worker. Do
		// not let the next phase mutate an already published checkpoint.
		saved := progress
		owned := *state
		owned.HashState = append([]byte(nil), state.HashState...)
		saved.OriginRestore = &owned
		return w.checkpointMaintenance(op, saved)
	}
	next := func(phase string) error { state.Phase = phase; state.Cursor = ""; return checkpoint("", 0) }
	for state.Phase != "retire native" {
		if err = check(); err != nil {
			return err
		}
		switch state.Phase {
		case "routing":
			var debt uint64
			debt, err = owner.PrepareLegacyWorkExport(ctx)
			if err == nil && debt == 0 {
				err = next("lifecycle")
			} else if err == nil {
				err = checkpoint("", 0)
			}
		case "lifecycle":
			var debt uint64
			debt, err = owner.PrepareLegacyLifecycleExport(ctx)
			if err == nil && debt == 0 {
				err = next("reports")
			} else if err == nil {
				err = checkpoint("", 0)
			}
		case "reports":
			var debt uint64
			debt, err = owner.ProjectReports(ctx)
			if err == nil && debt == 0 {
				err = next("reset revisits")
			} else if err == nil {
				err = checkpoint("", 0)
			}
		case "reset revisits":
			var cursor string
			var n int
			var done bool
			cursor, n, done, err = source.ResetNativeScheduledRevisits(ctx, state.Cursor, 128)
			if err == nil {
				err = checkpoint(cursor, int64(n))
			}
			if err == nil && done {
				err = next("reset retired projection")
			}
		case "reset retired projection":
			var cursor string
			var n int
			var done bool
			cursor, n, done, err = source.ResetNativeLegacyProjection(ctx, state.Cursor, 128)
			if err == nil {
				err = checkpoint(cursor, int64(n))
			}
			if err == nil && done {
				err = next("reset retired detectors")
			}
		case "reset retired detectors":
			var cursor string
			var n int
			var done bool
			cursor, n, done, err = source.ResetNativeDetectorState(ctx, state.Cursor, 128)
			if err == nil {
				err = checkpoint(cursor, int64(n))
			}
			if err == nil && done {
				err = next("evidence")
			}
		case "evidence":
			err = owner.RestoreLegacyEvidence(ctx, progress.SourceSet, source, state.Cursor, checkpoint)
			if err == nil {
				err = next("source routing")
			}
		case "source routing":
			var cursor string
			var n int
			var done bool
			cursor, n, done, err = source.RefreshNativeSourceRouting(ctx, state.Cursor, 128)
			if err == nil {
				err = checkpoint(cursor, int64(n))
			}
			if err == nil && done {
				err = next("deliveries")
			}
		case "deliveries":
			err = owner.RestoreLegacyWork(ctx, progress.SourceSet, source, destination, state.Cursor, true, checkpoint)
			if err == nil {
				err = next("receipts")
			}
		case "receipts":
			err = w.restoreNativeReceiptPhase(ctx, owner, source, ledger, &progress, checkpoint)
			if err == nil {
				err = next("receipt commit")
			}
		case "receipt commit":
			h := sha256.New()
			if len(state.HashState) > 0 {
				err = h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state.HashState)
			}
			if err == nil {
				var digest [32]byte
				copy(digest[:], h.Sum(nil))
				err = ledger.FinishLegacyURLReceiptRestore(ctx, progress.SourceSet, digest, state.Known, state.Visited)
			}
			if err == nil {
				err = next("terminals")
			}
		case "terminals":
			err = owner.RestoreLegacyTerminals(ctx, progress.SourceSet, source, state.Cursor, checkpoint)
			if err == nil {
				err = next("pending")
			}
		case "pending":
			err = owner.RestoreLegacyWork(ctx, progress.SourceSet, source, destination, state.Cursor, false, checkpoint)
			if err == nil {
				err = next("dispatch budget")
			}
		case "dispatch budget":
			var counts map[string]int64
			counts, err = owner.Counts()
			if err == nil {
				err = source.RestoreNativeDispatchCount(ctx, progress.SourceSet, counts["dispatched"])
			}
			if err == nil {
				err = next("projection revision")
			}
		case "projection revision":
			var revision int64
			revision, err = ledger.RepeatedRevision(ctx)
			if err == nil {
				state.ProjectionRevision, err = source.RestoreNativeProjectionRevision(ctx, progress.SourceSet, revision)
			}
			if err == nil {
				err = next("projection ownership")
			}
		case "projection ownership":
			err = ledger.RestoreLegacyRepeatedProjection(ctx, progress.SourceSet, state.ProjectionRevision)
			if err == nil {
				err = next("retire native")
			}
		default:
			return fmt.Errorf("unknown reverse projection phase %q", state.Phase)
		}
		if err != nil {
			return err
		}
	}
	if err = owner.Close(); err != nil {
		return err
	}
	if err = destination.(io.Closer).Close(); err != nil {
		return err
	}
	if err = source.Close(); err != nil {
		return err
	}
	if err = ledger.Close(); err != nil {
		return err
	}
	if err = check(); err != nil {
		return err
	}
	return w.finishNativeOriginRestore(ctx, r, op, run, app.Config, native, &progress, index)
}

func (w *Workspace) restoreNativeReceiptPhase(ctx context.Context, owner nativeRestoreOwner, source *frontier.MigrationSource, ledger *report.Store, progress *MaintenanceProgress, checkpoint func(string, int64) error) error {
	state := progress.OriginRestore
	if err := ledger.BeginLegacyURLReceiptRestore(ctx, progress.SourceSet); err != nil {
		return err
	}
	after, err := hex.DecodeString(state.Cursor)
	if err != nil {
		return err
	}
	reader, err := owner.OpenURLReceiptSnapshotAfter(ctx, after)
	if err != nil {
		return err
	}
	defer reader.Close()
	h := sha256.New()
	if len(state.HashState) > 0 {
		if err = h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state.HashState); err != nil {
			return err
		}
	}
	for {
		rows, done, err := reader.Next(ctx, 128)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			uris, err := owner.ResolveSchedulingReceipts(ctx, rows)
			if err != nil {
				return err
			}
			if len(uris) > 0 {
				if err = source.ReconcileNativeSchedulingForJob(ctx, progress.SourceSet, uris); err != nil {
					return err
				}
			}
			if err = ledger.AppendLegacyURLReceiptRestore(ctx, progress.SourceSet, rows); err != nil {
				return err
			}
			for _, row := range rows {
				report.HashURLReceipt(h, row)
				state.Known++
				if row.Visited {
					state.Visited++
				}
			}
			state.HashState, err = h.(encoding.BinaryMarshaler).MarshalBinary()
			if err != nil {
				return err
			}
			if err = checkpoint(hex.EncodeToString(rows[len(rows)-1].Key[:]), int64(len(rows))); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
	}
}
