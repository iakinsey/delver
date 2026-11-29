package application

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

// Preparation is non-destructive. Certificates are bound to the selected run,
// complete settings, policy rules, source identities and every original record.
type textPreparation struct {
	MaintenanceProgress
	CrawlID          string   `json:"crawl_id"`
	Prepared         bool     `json:"prepared"`
	Configuration    string   `json:"configuration"`
	SourceIdentities []string `json:"source_identities"`
}

func textSourceIdentity(path string) (string, int64, error) {
	f, e := history.Open(path)
	if e != nil {
		return "", 0, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return "", 0, e
	}
	return fmt.Sprintf("%s:%d:%d", savedFileIdentity(info), info.Size(), info.ModTime().UnixNano()), info.Size(), nil
}
func (w *Workspace) executeTextPreparation(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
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
	if run.State != "paused" && run.State != "stopped" && run.State != "completed" {
		return fmt.Errorf("pause or stop the run before text preparation")
	}
	app, e := prepareRunPipeline(w.runRoot(r.ID, run.ID), run)
	if e != nil {
		return e
	}
	settings := contentSettings(app)
	fingerprint, e := textConfigurationFingerprint(run, w.protection.RulesDigest())
	if e != nil {
		return e
	}

	paths, e := resultPaths(run, w.runRoot(r.ID, run.ID))
	if e != nil {
		return e
	}
	if len(paths) == 0 {
		groups, e := contentIndexedAddresses(app)
		if e != nil {
			return e
		}
		if len(groups) == 0 {
			return fmt.Errorf("text preparation requires a supported saved-record source")
		}
	}
	sourceSet, _ := json.Marshal(paths)
	p := textPreparation{MaintenanceProgress: MaintenanceProgress{ConfigurationSHA256: fingerprint, Kind: "text_prepare", JobID: op.ID, RunID: run.ID, Phase: "preparing", Sources: len(paths), RulesDigest: w.protection.RulesDigest(), SourceSet: fmt.Sprintf("%x", sha256.Sum256(sourceSet))}, CrawlID: r.ID, Configuration: fingerprint}
	ledger, e := report.Open(savedRunReportPath(w.runRoot(r.ID, run.ID), run), false)
	if e != nil {
		return e
	}
	defer ledger.Close()
	ledger.SetProtection(w.protection)
	if e = ledger.EnsureContentRetention(ctx); e != nil {
		return e
	}
	if req.Resume != "" {
		p.JobID = req.Resume
	}
	raw, e := ledger.LoadContentRetention(ctx, p.JobID)
	if e == nil {
		var previous textPreparation
		if e = json.Unmarshal(raw, &previous); e != nil {
			return e
		}
		if previous.Configuration != fingerprint || previous.SourceSet != p.SourceSet || previous.RunID != run.ID {
			return fmt.Errorf("text preparation settings or sources changed; start a new operation")
		}
		p = previous
	} else if !errors.Is(e, sql.ErrNoRows) {
		return e
	} else if req.Resume != "" {
		return fmt.Errorf("text preparation checkpoint unavailable")
	}
	if len(p.SourceIdentities) == 0 {
		for _, path := range paths {
			identity, _, err := textSourceIdentity(path)
			if err != nil {
				return fmt.Errorf("saved source unavailable: %w", err)
			}
			p.SourceIdentities = append(p.SourceIdentities, identity)
		}
	}
	// Recheck every source on resume; never silently restart over an edited file.
	for i, path := range paths {
		identity, _, err := textSourceIdentity(path)
		if err != nil {
			return err
		}
		if identity != p.SourceIdentities[i] {
			return fmt.Errorf("saved source changed; start a new preparation")
		}
	}
	if p.Complete && p.Phase == "local_sources_verified" {
		return w.checkpointMaintenance(op, p.MaintenanceProgress)
	}
	if e = ledger.CommitContentRetention(ctx, p.JobID, p, nil); e != nil {
		return e
	}
	last := time.Time{}
	for p.SourceIndex < len(paths) {
		path := paths[p.SourceIndex]
		e = func() error {
			f, err := history.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return err
			}
			p.File = path
			p.Limit = info.Size()
			if _, err = f.Seek(p.Offset, io.SeekStart); err != nil {
				return err
			}
			reader := bufio.NewReaderSize(io.LimitReader(f, p.Limit-p.Offset), 64<<10)
			for {
				batch := []report.ContentReceipt{}
				eof := false
				for len(batch) < 128 {
					if err = ctx.Err(); err != nil {
						return err
					}
					if w.protection.RulesDigest() != p.RulesDigest {
						return fmt.Errorf("protection rules changed; prepare again")
					}
					offset := p.Offset
					line, readErr := history.ReadLine(reader)
					if readErr != nil && readErr != io.EOF {
						return readErr
					}
					if len(line) > 0 {
						if line[len(line)-1] != '\n' {
							return fmt.Errorf("uncommitted historical tail prevents text preparation")
						}
						proof, err := content.Compare(line, settings, w.protection, app.Config.ContentBodyFields...)
						if err != nil {
							return fmt.Errorf("historical comparison at offset %d: %w", offset, err)
						}
						if err = w.enforcePreparedAssessment(proof, r.ID, run.ID, run.Definition.RestrictedPurgeDepth); err != nil {
							return err
						}
						batch = append(batch, report.ContentReceipt{Source: path, Position: offset, Proof: proof})
						p.Records++
						p.TextOutputs += int64(proof.TextOutputs)
						p.NgramOutputs += int64(proof.NgramOutputs)
						if proof.BodyAvailable {
							p.Evaluable++
						} else {
							p.Unavailable++
						}
						p.Offset += int64(len(line))
					}
					if readErr == io.EOF {
						eof = true
						break
					}
				}
				if eof {
					p.SourceIndex++
					p.Offset = 0
				}
				if err = ledger.CommitContentRetention(ctx, p.JobID, p, batch); err != nil {
					return err
				}
				if time.Since(last) > time.Second {
					if err = w.checkpointMaintenance(op, p.MaintenanceProgress); err != nil {
						return err
					}
					last = time.Now()
				}
				if eof {
					return nil
				}
			}
		}()
		if e != nil {
			return e
		}
	}

	if e = w.prepareContentQueues(ctx, r, slot, run, app, ledger, &p, op); e != nil {
		return e
	}
	for i, path := range paths {
		identity, _, err := textSourceIdentity(path)
		if err != nil {
			return err
		}
		if identity != p.SourceIdentities[i] {
			return fmt.Errorf("saved source changed during preparation")
		}
	}
	if e = w.prepareIndexedContent(ctx, r, run, app, ledger, &p); e != nil {
		return e
	}
	// Offline recovery copies remain separate destinations.
	// Only a complete destination inventory can authorize global removal.
	for i, path := range paths {
		count, err := ledger.ContentReceiptCount(ctx, p.JobID, path)
		if err != nil {
			return err
		}
		_, size, err := textSourceIdentity(path)
		if err != nil {
			return err
		}
		if err = ledger.CommitContentRetention(ctx, p.JobID, p, nil, report.ContentSource{Source: path, Kind: "jsonl", Identity: p.SourceIdentities[i], Bytes: size, Observations: count}); err != nil {
			return err
		}
	}
	p.DestinationsTotal, p.DestinationsComplete, e = ledger.ContentDestinationCounts(ctx, p.JobID)
	if e != nil {
		return e
	}
	p.Prepared = true
	p.RecordParityComplete = true
	p.ReadComplete = true
	p.Complete = true
	p.Phase = "local_sources_verified"
	if e = ledger.CommitContentRetention(ctx, p.JobID, p, nil); e != nil {
		return e
	}
	return w.checkpointMaintenance(op, p.MaintenanceProgress)
}
func (w *Workspace) enforcePreparedAssessment(proof content.Comparison, crawl, run string, depth int) error {
	if proof.Evidence == nil {
		return fmt.Errorf("prepared protection evidence missing")
	}
	var stored repetition.StoredProfile
	if e := json.Unmarshal(proof.Evidence.Repeated, &stored); e != nil {
		return e
	}
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: stored.URI}, EffectiveURI: stored.EffectiveURI}, AnalysisEvidence: proof.Evidence}
	return content.Enforce(c, w.protection, crawl, run, depth)
}
