package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

// Offline copy proofs are operator-supplied inspection results, as with the
// existing recovery-copy tool. They are bound to the exact run, settings and
// original/replacement hashes; a filename alone never establishes ownership.
type TextCopyProof = content.CopyProof

func textConfigurationFingerprint(run CrawlRun, rules string) (string, error) {
	encoded, e := json.Marshal(struct {
		Run                            string
		Definition                     CrawlDefinition
		Expert                         interface{}
		Rules                          string
		Evidence, Repeated, Protection int
	}{run.ID, run.Definition, run.Expert, rules, 1, repetition.ProfileVersion, protection.AssessmentVersion})
	if e != nil {
		return "", e
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}
func validContentSHA(raw string) bool {
	decoded, e := hex.DecodeString(raw)
	return e == nil && len(decoded) == 32
}
func validateTextCopies(crawl string, p textPreparation, copies []TextCopyProof, known []protection.RecoveryCopy) error {
	seen := map[string]TextCopyProof{}
	for _, proof := range copies {
		key := proof.Host + "\x00" + proof.Path
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("duplicate recovery-copy proof")
		}
		if proof.ID == "" || proof.Host == "" || proof.Path == "" || proof.CrawlID != crawl || proof.RunID != p.RunID || proof.Configuration != p.Configuration || !validContentSHA(proof.Before) || !validContentSHA(proof.After) {
			return fmt.Errorf("recovery-copy proof identity or configuration mismatch")
		}
		switch proof.Format {
		case "jsonl", "frontier", "tar", "sqlite-gzip", "report-sqlite", "metadata", "directory":
		default:
			return fmt.Errorf("unsupported recovery-copy proof format")
		}
		if !proof.ParityPassed || !proof.Verified || proof.FrontierRebuildRequired || proof.Unknown != 0 || proof.TextOutputs != 0 || proof.NgramOutputs != 0 || proof.Compared < 0 || proof.Unavailable < 0 {
			return fmt.Errorf("recovery copy is not verified free of retained text and n-grams")
		}
		seen[key] = proof
	}
	for _, copy := range known {
		if copy.Removed {
			continue
		}
		proof, exists := seen[copy.Host+"\x00"+copy.Path]
		if !exists || proof.ID != copy.ID || (proof.Before != copy.SHA256 && proof.After != copy.SHA256) {
			return fmt.Errorf("registered recovery copy lacks a matching retention proof")
		}
	}
	return nil
}
func contentProofs(ctx context.Context, ledger *report.Store, job, source string) ([]content.Comparison, error) {
	reader := contentReceiptReader{ctx: ctx, ledger: ledger, job: job, source: source, cursor: -1}
	out := []content.Comparison{}
	for {
		proof, e := reader.next()
		if e == io.EOF {
			return out, nil
		}
		if e != nil {
			return nil, e
		}
		out = append(out, proof)
	}
}
func (w *Workspace) verifyContentDocument(ctx context.Context, ledger *report.Store, p *textPreparation, app config.Application, source, kind string, raw []byte) (report.ContentSource, []content.Comparison, error) {
	stored, e := ledger.ContentSource(ctx, p.JobID, source)
	if e != nil {
		return stored, nil, fmt.Errorf("unprepared storage destination: %w", e)
	}
	if stored.Kind != kind {
		return stored, nil, fmt.Errorf("storage destination type changed")
	}
	proofs, e := contentProofs(ctx, ledger, p.JobID, source)
	if e != nil {
		return stored, nil, e
	}
	if int64(len(proofs)) != stored.Observations {
		return stored, nil, fmt.Errorf("stored comparison receipts missing")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if stored.Removed && len(proofs) > 0 {
		if e = content.VerifyDocumentRemoved(raw, proofs, app.Config.ContentBodyFields...); e != nil {
			return stored, nil, e
		}
	}
	if digest != stored.Identity {
		if len(proofs) == 0 {
			return stored, nil, fmt.Errorf("storage destination changed since preparation")
		}
		if e = content.VerifyDocumentRemoved(raw, proofs, app.Config.ContentBodyFields...); e != nil {
			return stored, nil, e
		}
	}
	return stored, proofs, nil
}
func (w *Workspace) walkRemovalQueues(ctx context.Context, r *CrawlRecord, slot *crawlSlot, run CrawlRun, app config.Application, ledger *report.Store, p *textPreparation, remove bool) error {
	counts := map[string]int64{}
	if e := w.walkContentQueues(ctx, r, slot, run, app, func(source, kind string, raw []byte, replace func([]byte) error) error {
		stored, proofs, e := w.verifyContentDocument(ctx, ledger, p, app, source, kind, raw)
		if e != nil {
			return e
		}
		counts[kind]++
		if !remove {
			return nil
		}
		clean := raw
		if len(proofs) > 0 {
			clean, e = content.RewriteDocumentVerified(raw, proofs, contentSettings(app), w.protection, app.Config.ContentBodyFields...)
			if e != nil {
				return e
			}
			if e = replace(clean); e != nil {
				return e
			}
			if e = content.VerifyDocumentRemoved(clean, proofs, app.Config.ContentBodyFields...); e != nil {
				return e
			}
		}
		stored.Removed = true
		stored.After = fmt.Sprintf("%x", sha256.Sum256(clean))
		return ledger.CommitContentRetention(ctx, p.JobID, p, nil, stored)
	}); e != nil {
		return e
	}
	after := ""
	expected := map[string]int64{}
	for {
		sources, e := ledger.ContentSources(ctx, p.JobID, after)
		if e != nil {
			return e
		}
		if len(sources) == 0 {
			break
		}
		for _, source := range sources {
			after = source.Source
			if source.Kind == "queue_file" || source.Kind == "queue_db" {
				expected[source.Kind]++
			}
		}
	}
	for _, kind := range []string{"queue_file", "queue_db"} {
		if counts[kind] != expected[kind] {
			return fmt.Errorf("queue source inventory changed")
		}
	}
	return nil
}
func (w *Workspace) executeTextRemoval(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req maintenanceRequest
	if e := json.Unmarshal(op.Input, &req); e != nil {
		return e
	}
	if !req.Confirm || !req.InventoryComplete || req.Preparation == "" {
		return fmt.Errorf("verified recovery-copy inventory, preparation ID and confirmation required")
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
	if run.State != "paused" && run.State != "stopped" && run.State != "completed" {
		return fmt.Errorf("pause or stop the run before text removal")
	}
	if e = w.protection.CleanupFailure(); e != nil {
		return e
	}
	if w.protection.HasUnfinished() {
		return fmt.Errorf("restricted-content cleanup must finish before text removal")
	}
	app, e := prepareRunPipeline(w.runRoot(r.ID, run.ID), run)
	if e != nil {
		return e
	}
	if app.Config.RetainTextContent {
		return fmt.Errorf("disable text retention before removal")
	}
	ledger, e := report.Open(savedRunReportPath(w.runRoot(r.ID, run.ID), run), false)
	if e != nil {
		return e
	}
	defer ledger.Close()
	ledger.SetProtection(w.protection)
	if e = ledger.EnsureContentRetention(ctx); e != nil {
		return e
	}
	raw, e := ledger.LoadContentRetention(ctx, req.Preparation)
	if e != nil {
		return e
	}
	var p textPreparation
	if e = json.Unmarshal(raw, &p); e != nil {
		return e
	}
	fingerprint, e := textConfigurationFingerprint(run, w.protection.RulesDigest())
	if e != nil {
		return e
	}
	parityComplete := p.RecordParityComplete
	if p.ShadowComplete {
		parityComplete = p.BaselineAnalysisSHA256 != "" && p.BaselineAnalysisSHA256 == p.EvidenceAnalysisSHA256
	}
	if p.RunID != run.ID || p.Configuration != fingerprint || !p.Prepared || !p.ReadComplete || !parityComplete {
		return fmt.Errorf("text-removal parity gate has not passed under the current configuration")
	}
	if e = validateTextCopies(r.ID, p, req.Copies, w.protection.Configuration().RecoveryCopies); e != nil {
		return e
	}

	paths, e := resultPaths(run, w.runRoot(r.ID, run.ID))
	if e != nil {
		return e
	}
	p.DestinationsTotal, p.DestinationsComplete, e = ledger.ContentDestinationCounts(ctx, p.JobID)
	if e != nil {
		return e
	}
	p.Kind = "text_remove"
	p.Complete = false
	p.Phase = "verifying_destinations"
	if e = w.checkpointMaintenance(op, p.MaintenanceProgress); e != nil {
		return e
	}
	if e = w.waitTextReaders(ctx, savedRunReportPath(w.runRoot(r.ID, run.ID), run)); e != nil {
		return e
	}
	if e = w.walkRemovalQueues(ctx, r, slot, run, app, ledger, &p, false); e != nil {
		return e
	}
	if e = w.walkRemovalIndexed(ctx, r, run, app, ledger, &p, false); e != nil {
		return e
	}
	// Validate all original records before the first destination is modified.
	for _, path := range paths {
		if e = verifyOriginalOrRemovedHistory(ctx, path, p.JobID, ledger, contentSettings(app), w.protection, app.Config.ContentBodyFields); e != nil {
			return e
		}
	}
	p.Phase = "removing_text_and_ngrams"
	if e = ledger.CommitContentRetention(ctx, p.JobID, p, nil); e != nil {
		return e
	}
	last := time.Time{}
	for _, path := range paths {
		p.File = path
		if e = rewritePreparedHistory(ctx, path, p.JobID, ledger, contentSettings(app), w.protection, app.Config.ContentBodyFields, func(n int64) error {
			p.Offset = n
			if time.Since(last) > time.Second {
				last = time.Now()
				return w.checkpointMaintenance(op, p.MaintenanceProgress)
			}
			return nil
		}); e != nil {
			return e
		}
		if e = refreshContentResultWriters(slot, run.ID); e != nil {
			return e
		}
		source, e := ledger.ContentSource(ctx, p.JobID, path)
		if e != nil {
			return e
		}
		source.Removed = true
		if e = ledger.CommitContentRetention(ctx, p.JobID, p, nil, source); e != nil {
			return e
		}
	}
	if e = w.walkRemovalQueues(ctx, r, slot, run, app, ledger, &p, true); e != nil {
		return e
	}
	if e = w.compactContentQueues(ctx, r, slot, run, app); e != nil {
		return e
	}
	if e = w.walkRemovalQueues(ctx, r, slot, run, app, ledger, &p, false); e != nil {
		return e
	}
	if e = w.walkRemovalIndexed(ctx, r, run, app, ledger, &p, true); e != nil {
		return e
	}
	if e = w.walkRemovalIndexed(ctx, r, run, app, ledger, &p, false); e != nil {
		return e
	}
	for _, path := range paths {
		if e = verifyRewrittenHistory(ctx, path, p.JobID, ledger, app.Config.ContentBodyFields); e != nil {
			return e
		}
	}
	if w.protection.RulesDigest() != p.RulesDigest {
		return fmt.Errorf("protection rules changed; prepare remaining records again")
	}
	p.DestinationsTotal, p.DestinationsComplete, e = ledger.ContentDestinationCounts(ctx, p.JobID)
	if e != nil {
		return e
	}
	if p.DestinationsComplete != p.DestinationsTotal {
		return fmt.Errorf("storage destination cleanup remains incomplete")
	}
	p.Phase = "completed"
	p.Complete = true
	if e = ledger.CommitContentRetention(ctx, p.JobID, p, nil); e != nil {
		return e
	}
	return w.checkpointMaintenance(op, p.MaintenanceProgress)
}

// Pausing retains sink instances. Release their original inodes before a
// destination is marked removed; waiting for the next append would retain text.
func refreshContentResultWriters(slot *crawlSlot, runID string) error {
	if slot == nil {
		return nil
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.supervisor == nil || slot.supervisor.runID != runID || slot.supervisor.control == nil {
		return nil
	}
	c := slot.supervisor.control
	c.storageMu.RLock()
	defer c.storageMu.RUnlock()
	c.mu.Lock()
	prepared := c.prepared
	c.mu.Unlock()
	if prepared == nil {
		return nil
	}
	for _, definition := range prepared.app.Workers {
		if definition.Type != "jsonl_sink" {
			continue
		}
		refresher, ok := prepared.workers[definition.Name].(interface{ RefreshHistory() error })
		if !ok {
			return fmt.Errorf("result sink does not support releasing replaced files")
		}
		if err := refresher.RefreshHistory(); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) waitTextReaders(ctx context.Context, path string) error {
	timer := time.NewTicker(50 * time.Millisecond)
	defer timer.Stop()
	for {
		w.mu.Lock()
		active := w.reportImports[path]
		w.mu.Unlock()
		if !active {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (w *Workspace) compactContentQueues(ctx context.Context, r *CrawlRecord, slot *crawlSlot, run CrawlRun, app config.Application) error {
	for _, resource := range app.Resources {
		if resource.Type != "crawl_queue" {
			continue
		}
		params := queue.CrawlQueueParams{MaxAttempts: 3}
		if e := json.Unmarshal(resource.Parameters, &params); e != nil {
			return e
		}
		if e := w.withContentQueue(ctx, slot, run, params, func(q queue.ContentMaintenance) error { return q.CompactStoredContent(ctx) }); e != nil {
			return e
		}
	}
	return nil
}
