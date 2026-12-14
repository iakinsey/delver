package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/util"
)

type primaryMigrationTarget interface {
	ImportPrimaryMigrationPage(context.Context, string, frontier.PrimaryMigrationPage) error
	Counts() (map[string]int64, error)
	io.Closer
}

type revisitMigrationTarget interface {
	ImportRevisitMigrationPage(context.Context, string, frontier.RevisitMigrationPage) error
}

type trapMigrationTarget interface {
	ImportLegacyTrapDecisions(context.Context, []frontier.TrapDecision) error
	SetTrapAllowed(context.Context, string) error
	ProjectReports(context.Context) (uint64, error)
}

// The existing operation journal owns the cursor. No worker is started here,
// and neither the old database nor its staged backlog is removed at cutover.
func (w *Workspace) executeOriginFirstMigration(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req maintenanceRequest
	if err := json.Unmarshal(op.Input, &req); err != nil {
		return err
	}
	ctx, done, err := w.maintenanceContext(r, op)
	if err != nil {
		return err
	}
	defer done()
	release, err := w.holdProtectionCleanup(ctx)
	if err != nil {
		return err
	}
	defer release()
	slot.mu.Lock()
	defer slot.mu.Unlock()
	run, err := w.maintenanceRun(r, req.RunID)
	if err != nil {
		return err
	}
	if run.Expert != nil {
		return fmt.Errorf("custom pipelines require an explicit frontier migration")
	}
	if run.State == "running" || run.State == "starting" || run.State == "pausing" {
		return fmt.Errorf("pause or stop the run before frontier migration")
	}
	// Report sanitation removes incoming edges. Freeze pending propagation
	// first, while detecting runs still have their pre-migration pipelines.
	// Cleanup is held above, so its target capture cannot race this step.
	for _, incident := range w.protection.Incidents() {
		if incident.Kind != "restricted" || incident.Depth == 0 || incident.Progress["targets"] == "captured" || incident.State == "cancelled" || incident.State == "completed" || incident.State == "waiting_for_recovery" {
			continue
		}
		if _, err = w.captureProtectionTargets(ctx, incident); err != nil {
			return fmt.Errorf("capture protection targets before frontier migration: %w", err)
		}
	}
	root := w.runRoot(r.ID, run.ID)
	app, err := compileCrawl(root, run.ID, run.Definition, true)
	if err == nil {
		app, err = originPipeline(root, run.Definition, app)
	}
	if err == nil {
		app, err = prepareApplication(app)
	}
	if err != nil {
		return err
	}
	app.Config.HTTPClient.Protection = w.protection
	registryMutex.RLock()
	factory := resourceFactories["origin_frontier"]
	registryMutex.RUnlock()
	if factory == nil {
		return fmt.Errorf("origin frontier constructor is not registered")
	}
	w.mu.Lock()
	importing := w.reportImports[app.Config.API.OperationsPath+".report.sqlite"]
	w.mu.Unlock()
	if importing {
		return fmt.Errorf("report indexing is active; retry frontier migration after indexing finishes")
	}
	if slot.supervisor != nil {
		if err = slot.supervisor.Close(); err != nil {
			return err
		}
		slot.setSupervisor(nil)
	}
	var sourceParams frontier.StoreParams
	var targetParams json.RawMessage
	for _, resource := range app.Resources {
		switch resource.Type {
		case "origin_backlog":
			if err = json.Unmarshal(resource.Parameters, &sourceParams); err != nil {
				return err
			}
		case "origin_frontier":
			targetParams = resource.Parameters
		}
	}
	if sourceParams.Path == "" || len(targetParams) == 0 {
		return fmt.Errorf("migration source and destination required")
	}
	definition, _ := json.Marshal(run.Definition)
	definitionHash := fmt.Sprintf("%x", sha256.Sum256(definition))
	progress := MaintenanceProgress{Kind: "frontier_migrate", OriginMigrationVersion: 3, JobID: op.ID, RunID: run.ID, Phase: "preparing", SourceSet: op.ID, RulesDigest: w.protection.DestinationDigest(), ConfigurationSHA256: definitionHash}
	w.mu.Lock()
	if run.FrontierMigration != "" {
		if req.Resume != run.FrontierMigration {
			w.mu.Unlock()
			return fmt.Errorf("resume operation %s to continue frontier migration", run.FrontierMigration)
		}
		previous := r.Operations[run.ID+":"+req.Resume]
		if previous == nil {
			previous = r.Operations[req.Resume]
		}
		if previous == nil || previous.Action != "frontier_migrate" || previous.Maintenance == nil {
			w.mu.Unlock()
			return fmt.Errorf("migration checkpoint unavailable")
		}
		progress = *previous.Maintenance
		if progress.OriginMigrationVersion != 2 && progress.OriginMigrationVersion != 3 {
			w.mu.Unlock()
			return fmt.Errorf("frontier migration checkpoint predates durable dispatch accounting; source reconciliation required")
		}
		progress.OriginMigrationVersion = 3
		progress.JobID = op.ID
		if progress.RulesDigest != w.protection.DestinationDigest() || progress.ConfigurationSHA256 != definitionHash {
			w.mu.Unlock()
			return fmt.Errorf("migration policy or configuration changed; cleanup and reconciliation required")
		}
	}
	if run.FrontierBackend == OriginFrontierBackend && run.FrontierMigration == "" {
		w.mu.Unlock()
		return nil
	}
	before, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	if err != nil {
		w.mu.Unlock()
		return err
	}
	if err = w.backupWorkspaceRegistry(before, fmt.Sprintf("crawls-before-origin-first-%x.json", sha256.Sum256(before))); err != nil {
		w.mu.Unlock()
		return err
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
		return fmt.Errorf("migration run disappeared")
	}
	previousMarker, previousVersion := r.Runs[index].FrontierMigration, w.registryVersion
	r.Runs[index].FrontierMigration = op.ID
	w.registryVersion = max(w.registryVersion, 6)
	checkpoint := progress
	op.Maintenance = &checkpoint
	if err = w.saveLocked(); err != nil {
		r.Runs[index].FrontierMigration = previousMarker
		w.registryVersion = previousVersion
		w.mu.Unlock()
		return err
	}
	w.mu.Unlock()
	source, err := frontier.OpenMigrationSource(sourceParams)
	if err != nil {
		return err
	}
	defer source.Close()
	source.SetProtection(w.protection)
	if !progress.DeliveriesPrepared {
		if progress.File != "" {
			return fmt.Errorf("migration primary import began without delivery reconciliation; restart preparation before activation")
		}
		progress.Phase = "reconciling durable deliveries"
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
		if err = reconcileOriginDeliveries(ctx, root, app, source); err != nil {
			return err
		}
		progress.DeliveriesPrepared = true
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
	}
	ledger, err := report.OpenForMaintenance(app.Config.API.OperationsPath+".report.sqlite", false)
	if err != nil {
		return err
	}
	defer ledger.Close()
	ledger.SetProtection(w.protection)
	if !progress.ReportsPrepared {
		progress.Phase = "sanitizing reports"
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
		policy := w.protection.RecoveryPolicy()
		if policy.Digest != progress.RulesDigest {
			return fmt.Errorf("protection changed before report preparation")
		}
		if err = prepareOriginReportProtection(ctx, ledger, policy); err != nil {
			return err
		}
		if w.protection.DestinationDigest() != progress.RulesDigest {
			return fmt.Errorf("protection changed during report preparation")
		}
		progress.ReportsPrepared = true
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
	}
	progress.Phase = "preparing reports"
	if err = w.checkpointMaintenance(op, progress); err != nil {
		return err
	}
	resource, err := factory(ctx, targetParams, RuntimeDependencies{Reporter: ledger, Configuration: app.Config})
	if err != nil {
		return err
	}
	target, ok := resource.(primaryMigrationTarget)
	if !ok {
		if closer, ok := resource.(io.Closer); ok {
			closer.Close()
		}
		return fmt.Errorf("origin frontier does not declare primary migration support")
	}
	defer target.Close()
	dispatchOwner, ok := resource.(interface {
		ImportLegacyDispatchCount(context.Context, string, int64) error
	})
	if !ok {
		return fmt.Errorf("origin frontier does not declare dispatch-budget migration support")
	}
	sourceDispatches, err := source.DispatchCount()
	if err != nil {
		return err
	}
	if err = dispatchOwner.ImportLegacyDispatchCount(ctx, progress.SourceSet, sourceDispatches); err != nil {
		return err
	}
	progress.Phase = "importing primary records"
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		if w.protection.DestinationDigest() != progress.RulesDigest {
			return fmt.Errorf("protection changed during frontier migration")
		}
		page, err := source.ReadPrimaryMigrationPage(ctx, progress.File, 128)
		if err != nil {
			return err
		}
		if page.Scanned == 0 && page.Done {
			break
		}
		identity := fmt.Sprintf("%s/%x", progress.SourceSet, sha256.Sum256([]byte(page.Cursor)))
		if err = target.ImportPrimaryMigrationPage(ctx, identity, page); err != nil {
			return err
		}
		for _, row := range page.Records {
			c := row.Candidate
			if c.Terminal == 0 && util.URLHostnameAllowed(c.Request.URI, app.Config.HTTPClient.AllowedHostSuffixes) && !util.URLFileExcluded(c.Request.URI, app.Config.HTTPClient.ExcludedExtensions) {
				progress.ShadowRecords++
			}
		}
		progress.File = page.Cursor
		progress.Records += int64(page.Scanned)
		progress.Blocked += int64(page.Blocked)
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
		if page.Done {
			break
		}
	}
	counts, err := target.Counts()
	if err != nil {
		return err
	}
	if counts["pending_and_active"] != progress.ShadowRecords {
		return fmt.Errorf("migration active count mismatch: have %d expected %d", counts["pending_and_active"], progress.ShadowRecords)
	}
	progress.Phase = "importing scheduled revisits"
	for !progress.RevisitsComplete {
		if err = ctx.Err(); err != nil {
			return err
		}
		if w.protection.DestinationDigest() != progress.RulesDigest {
			return fmt.Errorf("protection changed during revisit migration")
		}
		page, err := source.ReadRevisitMigrationPage(ctx, progress.RevisitCursor, 128)
		if err != nil {
			return err
		}
		if len(page.Records) > 0 {
			owner, ok := resource.(revisitMigrationTarget)
			if !ok {
				return fmt.Errorf("origin frontier does not declare revisit migration support")
			}
			identity := fmt.Sprintf("revisits/%s/%x", progress.SourceSet, sha256.Sum256([]byte(page.Cursor)))
			if err = owner.ImportRevisitMigrationPage(ctx, identity, page); err != nil {
				return err
			}
		}
		progress.RevisitCursor = page.Cursor
		progress.RevisitsComplete = page.Done
		progress.RevisitRecords += int64(len(page.Records))
		progress.Records += int64(page.Scanned)
		progress.Blocked += int64(page.Blocked)
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
	}
	// Import retained detector windows before activation. SQL reports preserve
	// their existing history; the frontier needs its own typed evidence and
	// exact-host routing so new discoveries do not start from empty families.
	progress.Phase = "importing detector history"
	for !progress.DetectorsComplete {
		if err = ctx.Err(); err != nil {
			return err
		}
		policy := w.protection.RecoveryPolicy()
		if policy.Digest != progress.RulesDigest {
			return fmt.Errorf("protection changed during detector migration")
		}
		matcher := protection.NewMatcher(policy.Entries, policy.Targets)
		blocked := func(raw string) bool { return matcher.Matches(raw) || matcher.MatchesDomain(raw) }
		imported := int64(0)
		page, err := source.ReadDetectorMigrationPage(ctx, progress.DetectorCursor, 128, blocked, func(row frontier.ReplayDetectorRecord) error {
			if !trap.IsMetadataKey(row.Key) && !strings.HasPrefix(row.Key, "trap/gateway/") && !strings.HasPrefix(row.Key, "trap/gateway-member/") && !strings.HasPrefix(row.Key, "trap/family/") && !strings.HasPrefix(row.Key, "repeated/family/") && !strings.HasPrefix(row.Key, "repeated/site/") && !strings.HasPrefix(row.Key, "repeated/member/") {
				return nil
			}
			owner, ok := resource.(interface {
				ImportLegacyDetectorRecord(context.Context, string, frontier.ReplayDetectorRecord) error
			})
			if !ok {
				return fmt.Errorf("origin frontier does not declare detector-history migration support")
			}
			if len(row.Value) == 0 {
				return applyOriginDetectorInvalidation(ctx, ledger, owner, progress.SourceSet, row, app.Config.RepeatedPages)
			}
			if err := owner.ImportLegacyDetectorRecord(ctx, progress.SourceSet, row); err != nil {
				return err
			}
			imported++
			return nil
		})
		if err != nil {
			return err
		}
		progress.DetectorCursor, progress.DetectorsComplete = page.After, page.Complete
		progress.DetectorRecords += imported
		progress.DetectorInvalidated += int64(page.Invalidated)
		progress.Records += int64(page.Records)
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
	}
	progress.Phase = "importing trap decisions"
	for !progress.TrapsComplete {
		page, err := source.ReadTrapMigrationPage(ctx, progress.TrapCursor, 128)
		if err != nil {
			return err
		}
		if len(page.Decisions)+len(page.Allowed) > 0 {
			owner, ok := resource.(trapMigrationTarget)
			if !ok {
				return fmt.Errorf("origin frontier does not declare trap migration support")
			}
			for _, allowed := range page.Allowed {
				if err = owner.SetTrapAllowed(ctx, allowed); err != nil {
					return err
				}
			}
			if err = owner.ImportLegacyTrapDecisions(ctx, page.Decisions); err != nil {
				return err
			}
		}
		progress.TrapCursor, progress.TrapsComplete = page.Cursor, page.Done
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
	}
	for !progress.ClassificationsComplete {
		owner, ok := resource.(interface {
			ReconcileImportedClassificationsPage(context.Context, int64) (int64, int, int, bool, error)
		})
		if !ok {
			return fmt.Errorf("origin frontier does not declare bounded classification reconciliation")
		}
		progress.Phase = "reconciling imported classifications"
		next, scanned, changed, complete, err := owner.ReconcileImportedClassificationsPage(ctx, progress.ClassificationCursor)
		if err != nil {
			return err
		}
		progress.ClassificationCursor, progress.ClassificationsComplete = next, complete
		progress.ClassificationRecords += int64(scanned)
		progress.ClassificationChanges += int64(changed)
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
	}
	if owner, ok := resource.(trapMigrationTarget); ok {
		progress.Phase = "projecting trap reports"
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
		for {
			debt, err := owner.ProjectReports(ctx)
			if err != nil {
				return err
			}
			if debt == 0 {
				break
			}
			if err = ctx.Err(); err != nil {
				return err
			}
		}
	}
	if preparer, ok := resource.(interface {
		PrepareReceiptCache(context.Context, func(int, uint64) error) error
	}); ok {
		progress.Phase = "preparing receipt cache"
		if err = w.checkpointMaintenance(op, progress); err != nil {
			return err
		}
		last := time.Time{}
		if err = preparer.PrepareReceiptCache(ctx, func(shard int, scanned uint64) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if time.Since(last) >= time.Second {
				progress.SourceIndex, progress.Offset = shard, int64(scanned)
				if err := w.checkpointMaintenance(op, progress); err != nil {
					return err
				}
				last = time.Now()
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err = target.Close(); err != nil {
		return err
	}
	if err = ledger.Close(); err != nil {
		return err
	}
	if err = source.Close(); err != nil {
		return err
	}
	if w.protection.DestinationDigest() != progress.RulesDigest {
		return fmt.Errorf("protection changed before frontier activation")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Runs[index].ID != run.ID || r.Runs[index].FrontierMigration != op.ID {
		return fmt.Errorf("migration identity changed")
	}
	old := r.Runs[index]
	r.Runs[index].FrontierMigration = ""
	r.Runs[index].FrontierBackend = OriginFrontierBackend
	progress.Phase = "completed"
	progress.Complete = true
	copy := progress
	priorProgress := op.Maintenance
	op.Maintenance = &copy
	if err = w.saveLocked(); err != nil {
		r.Runs[index] = old
		op.Maintenance = priorProgress
		return err
	}
	return nil
}

// Reuse the existing destination purge before importing legacy receipt keys.
// This is destination-level preparation, not a claim that workspace cleanup
// (including queues and recovery copies) has finished.
func prepareOriginReportProtection(ctx context.Context, ledger *report.Store, policy protection.RecoveryPolicy) error {
	if len(policy.Entries)+len(policy.Targets) == 0 {
		return nil
	}
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	if err := ledger.PurgeMatchingHosts(ctx, matcher.MatchesDomain); err != nil {
		return err
	}
	for _, entry := range policy.Entries {
		if !entry.Domain {
			if err := ledger.PurgeURL(ctx, entry.Value); err != nil {
				return err
			}
		}
	}
	return ledger.VerifyPurged(ctx, policy.Entries, policy.Targets)
}
