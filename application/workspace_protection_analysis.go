package application

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"io"
	"net/url"
	"os"
	"time"
)

func (w *Workspace) executeProtectionReassessment(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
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
	p := MaintenanceProgress{Kind: "protection_reassess", JobID: op.ID, RunID: run.ID, PolicyRevision: w.protection.Configuration().Revision, RulesDigest: w.protection.RulesDigest(), Phase: "network"}
	if req.Host != "" {
		p.Phase = "seed"
	}
	if req.Resume != "" {
		w.mu.Lock()
		var previous *Operation
		for _, x := range r.Operations {
			if x.ID == req.Resume && x.Action == "protection_reassess" {
				previous = x
			}
		}
		if previous == nil || previous.Maintenance == nil {
			w.mu.Unlock()
			return fmt.Errorf("reassessment checkpoint unavailable")
		}
		p = *previous.Maintenance
		var old maintenanceRequest
		e = json.Unmarshal(previous.Input, &old)
		w.mu.Unlock()
		if e != nil {
			return e
		}
		if old.Host != req.Host || old.ReviewDepth != req.ReviewDepth || old.CandidateLimit != req.CandidateLimit || p.RunID != run.ID {
			return fmt.Errorf("reassessment selection changed; start a new operation")
		}
		if p.RulesDigest != w.protection.RulesDigest() {
			return fmt.Errorf("protection rules changed; start a new reassessment")
		}
	}
	releaseCleanup, e := w.holdProtectionCleanup(ctx)
	if e != nil {
		return e
	}
	defer releaseCleanup()
	ledger, e := report.Open(savedRunReportPath(w.runRoot(r.ID, run.ID), run), false)
	if e != nil {
		return e
	}
	defer ledger.Close()
	ledger.SetProtection(w.protection)
	if e = ledger.EnsureProtectionAnalysis(ctx); e != nil {
		return e
	}
	raw, candidates, e := ledger.LoadProtectionAnalysis(ctx, p.JobID)
	if e == nil {
		if e = json.Unmarshal(raw, &p); e != nil {
			return e
		}
	} else {
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if req.Host != "" {
			candidates, p.GraphRevision, p.Partial, e = ledger.RelatedProtectionSites(ctx, req.Host, req.ReviewDepth, req.CandidateLimit)
			if e != nil {
				return e
			}
		}
		p.Candidates = len(candidates)
		if e = ledger.InitProtectionAnalysis(ctx, p.JobID, p, candidates); e != nil {
			return e
		}
	}
	selected := map[string]bool{}
	for _, name := range candidates {
		selected[name] = true
	}
	if e = w.checkpointMaintenance(op, p); e != nil {
		return e
	}
	paths, pathError := resultPaths(run, w.runRoot(r.ID, run.ID))
	if pathError != nil {
		return pathError
	}
	encodedSources, _ := json.Marshal(paths)
	sourceSet := fmt.Sprintf("%x", sha256.Sum256(encodedSources))
	if p.SourceSet != "" && p.SourceSet != sourceSet {
		return fmt.Errorf("stored sources changed; start a new reassessment")
	}
	p.SourceSet = sourceSet
	p.Sources = len(paths)
	last := time.Time{}
	drain := func() error {
		for {
			pending, e := ledger.PendingProtectionAnalysis(ctx, p.JobID)
			if e != nil {
				return e
			}
			if len(pending) == 0 {
				return nil
			}
			for _, rec := range pending {
				if w.protection.RulesDigest() != p.RulesDigest {
					return fmt.Errorf("protection rules changed; start a new reassessment")
				}
				switch rec.Assessment.Disposition {
				case "block":
					var incident protection.Incident
					incident, e = w.protection.Trigger(rec.Location, rec.Assessment.RuleID, r.ID, run.ID, run.Definition.RestrictedPurgeDepth)
					if errors.Is(e, protection.ErrBlocked) {
						e = nil
					}
					if e == nil {
						_, e = w.captureProtectionTargets(ctx, incident)
					}
				case "review":
					e = w.protection.RecordReview(rec.Location, rec.Assessment, r.ID, run.ID)
				}
				if e != nil {
					return e
				}
				if e = ledger.AppliedProtectionAnalysis(ctx, p.JobID, rec.ID); e != nil {
					return e
				}
			}
		}
	}
	if e = drain(); e != nil {
		return e
	}
	if !p.ReadComplete {
		useIndexed := true
		for _, path := range paths {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				useIndexed = false
				break
			}
		}
		if useIndexed {
			address, e := reassessmentIndexedAddress(run)
			if e != nil {
				return e
			}
			if e = w.assessIndexedHistory(ctx, r, run, op, ledger, &p, req, selected, address, drain); e != nil {
				return e
			}
		}
	}

	for !p.ReadComplete {
		if p.SourceIndex < 0 || p.SourceIndex >= len(paths) {
			return fmt.Errorf("stored source checkpoint invalid")
		}
		path := paths[p.SourceIndex]
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			p.Unavailable++
			advanceProtectionSource(&p, req.Host != "")
			if e = ledger.CommitProtectionAnalysis(ctx, p.JobID, p, nil); e != nil {
				return e
			}
			if e = w.checkpointMaintenance(op, p); e != nil {
				return e
			}
			continue
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if w.protection.RulesDigest() != p.RulesDigest {
			return fmt.Errorf("protection rules changed; start a new reassessment")
		}
		if e = drain(); e != nil {
			return e
		}

		slot.mu.Lock()
		e = func() error {
			defer slot.mu.Unlock()
			file, e := history.Open(path)
			if e != nil {
				return e
			}
			defer file.Close()
			info, e := file.Stat()
			if e != nil {
				return e
			}
			identity := savedFileIdentity(info)
			if p.File != identity || info.Size() < p.Offset {
				p.File = identity
				p.Offset = 0
				p.Limit = info.Size()
			}
			if _, e = file.Seek(p.Offset, io.SeekStart); e != nil {
				return e
			}
			reader := bufio.NewReaderSize(io.LimitReader(file, p.Limit-p.Offset), 64<<10)
			batch := []report.ProtectionReceipt{}
			for n := 0; n < 128; n++ {
				line, size, readErr := boundedAnalysisLine(ctx, reader)
				if size == 0 && readErr == io.EOF {
					advanceProtectionSource(&p, req.Host != "")
					break
				}
				if readErr != nil && readErr != io.EOF {
					return readErr
				}
				if size > 0 && readErr == io.EOF && len(line) > 0 && line[len(line)-1] != '\n' {
					p.Unavailable++
					advanceProtectionSource(&p, req.Host != "")
					break
				}
				p.Offset += size
				if line == nil {
					p.Oversized++
					continue
				}
				var envelope struct {
					Message struct {
						URI       string `json:"uri"`
						Effective string `json:"effective_uri"`
					} `json:"message"`
				}
				if json.Unmarshal(line, &envelope) != nil {
					p.Unavailable++
					continue
				}
				candidateURI := envelope.Message.Effective
				if candidateURI == "" {
					candidateURI = envelope.Message.URI
				}
				u, e := url.Parse(candidateURI)
				if e != nil {
					p.Unavailable++
					continue
				}
				canonical := site.Key(u.Hostname())
				if p.Phase == "seed" && canonical != site.Key(req.Host) || p.Phase != "seed" && req.Host != "" && !selected[canonical] {
					continue
				}
				var record types.Message
				var analysis message.CompositeAnalysis
				if json.Unmarshal(bytes.TrimSpace(line), &record) != nil || record.MessageType != types.CompositeAnalysisType || json.Unmarshal(record.Message, &analysis) != nil {
					p.Unavailable++
					continue
				}
				if e = w.protection.Check(candidateURI); e != nil {
					if errors.Is(e, protection.ErrBlocked) {
						continue
					}
					return e
				}
				assessment, covered, assessmentErr := content.Assessment(analysis, w.protection)
				if assessmentErr != nil {
					return assessmentErr
				}
				if !covered {
					p.Unavailable++
					if assessment.Disposition == "" {
						continue
					}
				}
				location, e := protection.NormalizeDestination(candidateURI)
				if e != nil {
					p.Unavailable++
					continue
				}
				id := report.RecordFromAnalysis("", analysis).Key
				batch = append(batch, report.ProtectionReceipt{ID: id, Location: location, Assessment: assessment})
				if p.Phase == "seed" {
					p.Phase = "network"
					p.SourceIndex = 0
					p.File = ""
					p.Limit = 0
					p.Offset = 0
					break
				}
			}
			return ledger.CommitProtectionAnalysis(ctx, p.JobID, p, batch)
		}()
		if e != nil {
			return e
		}
		if e = drain(); e != nil {
			return e
		}
		counts, e := ledger.ProtectionAnalysisCounts(ctx, p.JobID)
		if e != nil {
			return e
		}
		p.Records = counts["records"]
		p.Blocked = counts["block"]
		p.Reviews = counts["review"]
		if p.ReadComplete || time.Since(last) >= time.Second {
			if e = w.checkpointMaintenance(op, p); e != nil {
				return e
			}
			last = time.Now()
		}
	}
	releaseCleanup()
	// Classification completion is separate from physical purge completion. The
	// operation waits for managed cleanup rather than reporting success early.
	for w.protection.HasUnfinished() {
		if e = w.protection.CleanupFailure(); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	counts, e := ledger.ProtectionAnalysisCounts(ctx, p.JobID)
	if e != nil {
		return e
	}
	p.Records = counts["records"]
	p.Blocked = counts["block"]
	p.Reviews = counts["review"]
	if p.Blocked > 0 && w.protection.PendingRecoveryCopies() > 0 {
		p.Phase = "waiting_for_recovery"
		if e = w.checkpointMaintenance(op, p); e != nil {
			return e
		}
		return fmt.Errorf("recovery copy verification pending; resume after verification")
	}
	p.Complete = true
	p.Phase = "completed"
	p.Partial = p.Partial || p.Unavailable > 0 || p.Oversized > 0
	return w.checkpointMaintenance(op, p)
}

func advanceProtectionSource(p *MaintenanceProgress, hasSeed bool) {
	p.SourceIndex++
	if p.SourceIndex < p.Sources {
		p.File = ""
		p.Offset = 0
		p.Limit = 0
		return
	}
	if hasSeed && p.Phase == "seed" {
		p.SourceIndex = 0
		p.Phase = "network"
		p.Unavailable++
		p.File = ""
		p.Offset = 0
		p.Limit = 0
	} else {
		p.ReadComplete = true
		p.Phase = "cleanup"
	}
}
