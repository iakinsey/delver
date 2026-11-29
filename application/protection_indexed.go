package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"net/url"
)

func reassessmentIndexedAddress(run CrawlRun) (string, error) {
	if run.Expert == nil || !run.LogsScoped {
		return "", fmt.Errorf("surviving JSONL or crawl/run-scoped indexed history required")
	}
	for _, worker := range run.Expert.Workers {
		if worker.Type != "transformer" {
			continue
		}
		var p struct {
			Addresses []string `json:"search_addresses"`
			Enabled   []string `json:"enabled"`
		}
		if e := json.Unmarshal(worker.Parameters, &p); e != nil {
			return "", e
		}
		for _, name := range p.Enabled {
			if name == "composite" && len(p.Addresses) > 0 {
				return p.Addresses[0], nil
			}
		}
	}
	return "", fmt.Errorf("surviving JSONL or crawl/run-scoped indexed history required")
}

// Scroll tokens are ephemeral. After interruption, replay the bounded stream;
// durable per-delivery receipts suppress duplicate decisions, not retries.
func (w *Workspace) assessIndexedHistory(ctx context.Context, r *CrawlRecord, run CrawlRun, op *Operation, ledger *report.Store, p *MaintenanceProgress, req maintenanceRequest, selected map[string]bool, address string, drain func() error) error {
	for !p.ReadComplete {
		e := walkIndexed(ctx, address, r.ID, run.ID, true, func(hits []indexedAnalysis) error {
			if e := ctx.Err(); e != nil {
				return e
			}
			if w.protection.RulesDigest() != p.RulesDigest {
				return fmt.Errorf("protection rules changed; start a new reassessment")
			}
			batch := []report.ProtectionReceipt{}
			for _, hit := range hits {
				c := hit.Analysis
				raw := c.EffectiveURI
				if raw == "" {
					raw = c.URI
				}
				u, e := url.Parse(raw)
				if e != nil {
					p.Unavailable++
					continue
				}
				canonical := site.Key(u.Hostname())
				if p.Phase == "seed" && canonical != site.Key(req.Host) || p.Phase != "seed" && req.Host != "" && !selected[canonical] {
					continue
				}
				if e := w.protection.Check(raw); e != nil {
					if errors.Is(e, protection.ErrBlocked) {
						continue
					}
					return e
				}
				if text, ok := c.Features["text"].(string); ok && len(text) > 8<<20 {
					p.Oversized++
					p.Unavailable++
					continue
				}
				assessment, covered, assessmentErr := content.Assessment(c, w.protection)
				if assessmentErr != nil {
					return assessmentErr
				}
				if !covered {
					p.Unavailable++
					if assessment.Disposition == "" {
						continue
					}
				}
				location, e := protection.NormalizeDestination(raw)
				if e != nil {
					p.Unavailable++
					continue
				}
				batch = append(batch, report.ProtectionReceipt{ID: report.RecordFromAnalysis(hit.ID, c).Key, Location: location, Assessment: assessment})
			}
			if e := ledger.CommitProtectionAnalysis(ctx, p.JobID, p, batch); e != nil {
				return e
			}
			if e := drain(); e != nil {
				return e
			}
			return w.checkpointMaintenance(op, *p)
		})
		if e != nil {
			return e
		}
		if p.Phase == "seed" {
			p.Phase = "network"
		} else {
			p.ReadComplete = true
			p.Phase = "cleanup"
		}
		p.File = "indexed"
		if e = ledger.CommitProtectionAnalysis(ctx, p.JobID, p, nil); e != nil {
			return e
		}
	}
	return nil
}
