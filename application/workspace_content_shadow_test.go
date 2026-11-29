package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/gateway"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// Shadow stores are disposable derived state, never plaintext caches. They are
// removed on success/cancellation and before workspace startup after a crash.
// A resumed shadow phase restarts from empty stores; durable preparation receipts
// remain valid and are never counted twice.
func (w *Workspace) verifyTextShadow(ctx context.Context, r *CrawlRecord, slot *crawlSlot, run CrawlRun, app config.Application, paths []string, ledger *report.Store, p *textPreparation, op *Operation) (err error) {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	parent := filepath.Join(w.root, "text-analysis-scratch")
	if err = os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(parent, "shadow-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	settings := contentSettings(app)
	params := frontier.StoreParams{Path: filepath.Join(scratch, "baseline"), RepeatedPages: &settings, Traps: run.Definition.Traps, CacheBudgetMB: 32, MaxPending: 128}
	for _, resource := range app.Resources {
		if resource.Type == "frontier_store" {
			var configured frontier.StoreParams
			if e := json.Unmarshal(resource.Parameters, &configured); e != nil {
				return e
			}
			params.Traps = configured.Traps
			break
		}
	}
	first, err := frontier.OpenStore(params)
	if err != nil {
		return err
	}
	defer func() {
		if e := first.Close(); err == nil {
			err = e
		}
	}()
	params.Path = filepath.Join(scratch, "evidence")
	second, err := frontier.OpenStore(params)
	if err != nil {
		return err
	}
	defer func() {
		if e := second.Close(); err == nil {
			err = e
		}
	}()
	first.SetProtection(w.protection)
	second.SetProtection(w.protection)
	p.Phase = "verifying_analysis"
	p.ShadowRecords = 0
	p.ShadowComplete = false
	if err = w.checkpointMaintenance(op, p.MaintenanceProgress); err != nil {
		return err
	}

	a, b := []frontier.RepeatedAnalysis{}, []frontier.RepeatedAnalysis{}
	flush := func() error {
		if e := first.AnalyzeRepeatedBatch(ctx, a, 1); e != nil {
			return e
		}
		if e := second.AnalyzeRepeatedBatch(ctx, b, 1); e != nil {
			return e
		}
		a, b = nil, nil
		return w.checkpointMaintenance(op, p.MaintenanceProgress)
	}
	observe := func(raw []byte, source string, position int64) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		if w.protection.RulesDigest() != p.RulesDigest {
			return fmt.Errorf("protection rules changed during shadow analysis")
		}
		proof, e := ledger.ContentRetentionReceipt(ctx, p.JobID, source, position)
		if e != nil {
			return e
		}
		clean, e := content.RemoveVerified(raw, proof, settings, w.protection, app.Config.ContentBodyFields...)
		if e != nil {
			return e
		}
		var original, replay types.Message
		if e = content.Decode(raw, &original); e != nil {
			return e
		}
		if e = content.Decode(clean, &replay); e != nil {
			return e
		}
		var baseline, evidence message.CompositeAnalysis
		if e = content.Decode(original.Message, &baseline); e != nil {
			return e
		}
		if e = content.Decode(replay.Message, &evidence); e != nil {
			return e
		}
		if _, hasText := baseline.Features[features.TextField].(string); hasText {
			baseline.AnalysisEvidence = nil
		}
		var links features.URIs
		baseline.LoadPermissive(features.UrlField, &links)
		if settings.Mode != "off" {
			aa, e := first.PrepareRepeatedAnalysis(ctx, proof.RecordID, baseline, links)
			if e != nil {
				return e
			}
			bb, e := second.PrepareRepeatedAnalysis(ctx, proof.RecordID, evidence, links)
			if e != nil {
				return e
			}
			a = append(a, aa)
			b = append(b, bb)
		}
		for i, c := range []message.CompositeAnalysis{baseline, evidence} {
			store := first
			if i == 1 {
				store = second
			}
			if _, e = store.ObserveGateway(ctx, c, links); e != nil {
				return e
			}
			var adversarial features.Adversarial
			if c.LoadPermissive(features.AdversarialField, &adversarial) && adversarial.Structure != nil {
				if _, e = store.ObserveTrap(ctx, *adversarial.Structure); e != nil {
					return e
				}
			}
		}
		p.ShadowRecords++
		if p.ShadowRecords%128 == 0 {
			return flush()
		}
		return nil
	}
	for _, path := range paths {
		if err = func() error {
			f, e := history.Open(path)
			if e != nil {
				return e
			}
			defer f.Close()
			reader := bufio.NewReaderSize(f, 64<<10)
			var offset int64
			for {
				raw, readErr := history.ReadLine(reader)
				if readErr != nil && readErr != io.EOF {
					return readErr
				}
				if len(raw) > 0 {
					if e = observe(raw, path, offset); e != nil {
						return e
					}
					offset += int64(len(raw))
				}
				if readErr == io.EOF {
					return nil
				}
			}
		}(); err != nil {
			return err
		}
	}
	groups, err := contentIndexedAddresses(app)
	if err != nil {
		return err
	}
	for _, addresses := range groups {
		if err = gateway.WalkStoredAnalyses(ctx, addresses, r.ID, run.ID, func(hits []gateway.StoredAnalysis) error {
			for _, hit := range hits {
				raw, e := indexedContentEnvelope(hit)
				if e != nil {
					return e
				}
				if e = observe(raw, indexedContentSource(addresses, hit), 0); e != nil {
					return e
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err = flush(); err != nil {
		return err
	}

	before, keysA, err := first.AnalysisDigest(ctx)
	if err != nil {
		return err
	}
	after, keysB, err := second.AnalysisDigest(ctx)
	if err != nil {
		return err
	}
	if before != after || keysA != keysB {
		return fmt.Errorf("historical detector state differs between full-text and evidence analysis")
	}
	p.BaselineAnalysisSHA256 = before
	p.EvidenceAnalysisSHA256 = after
	p.ShadowComplete = true
	return nil
}
