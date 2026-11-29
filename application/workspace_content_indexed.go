package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/gateway"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
)

func contentIndexedAddresses(app config.Application) ([][]string, error) {
	groups := [][]string{}
	seen := map[string]bool{}
	for _, definition := range app.Workers {
		if definition.Type != "transformer" {
			continue
		}
		var p struct {
			Addresses []string `json:"search_addresses"`
			Enabled   []string `json:"enabled"`
		}
		if e := json.Unmarshal(definition.Parameters, &p); e != nil {
			return nil, e
		}
		for _, enabled := range p.Enabled {
			if enabled == "composite" {
				if len(p.Addresses) == 0 {
					return nil, fmt.Errorf("indexed retention requires explicit Elasticsearch addresses")
				}
				raw, _ := json.Marshal(p.Addresses)
				key := string(raw)
				if !seen[key] {
					groups = append(groups, p.Addresses)
					seen[key] = true
				}
			}
		}
	}
	return groups, nil
}
func indexedContentSource(addresses []string, hit gateway.StoredAnalysis) string {
	encoded, _ := json.Marshal(addresses)
	return fmt.Sprintf("elasticsearch:%x:%s:%s", sha256.Sum256(encoded), hit.Index, hit.ID)
}
func indexedContentEnvelope(hit gateway.StoredAnalysis) ([]byte, error) {
	return json.Marshal(types.Message{ID: hit.ID, MessageType: types.CompositeAnalysisType, Message: hit.Source})
}
func (w *Workspace) prepareIndexedContent(ctx context.Context, r *CrawlRecord, run CrawlRun, app config.Application, ledger *report.Store, p *textPreparation) error {
	groups, e := contentIndexedAddresses(app)
	if e != nil {
		return e
	}
	if len(groups) > 0 && !run.LogsScoped {
		return fmt.Errorf("unscoped indexed history blocks text cleanup")
	}
	for _, addresses := range groups {
		if e = gateway.WalkStoredAnalyses(ctx, addresses, r.ID, run.ID, func(hits []gateway.StoredAnalysis) error {
			for _, hit := range hits {
				raw, e := indexedContentEnvelope(hit)
				if e != nil {
					return e
				}
				if e = w.prepareContentDocument(ctx, ledger, p, app, indexedContentSource(addresses, hit), "elasticsearch", raw); e != nil {
					return e
				}
			}
			return nil
		}); e != nil {
			return e
		}
	}
	return nil
}
func (w *Workspace) walkRemovalIndexed(ctx context.Context, r *CrawlRecord, run CrawlRun, app config.Application, ledger *report.Store, p *textPreparation, remove bool) error {
	groups, e := contentIndexedAddresses(app)
	if e != nil {
		return e
	}
	var count int64
	for _, addresses := range groups {
		if e = gateway.WalkStoredAnalyses(ctx, addresses, r.ID, run.ID, func(hits []gateway.StoredAnalysis) error {
			for _, hit := range hits {
				raw, e := indexedContentEnvelope(hit)
				if e != nil {
					return e
				}
				source := indexedContentSource(addresses, hit)
				stored, proofs, e := w.verifyContentDocument(ctx, ledger, p, app, source, "elasticsearch", raw)
				if e != nil {
					return e
				}
				count++
				if !remove {
					continue
				}
				clean, e := content.RewriteDocumentVerified(raw, proofs, contentSettings(app), w.protection, app.Config.ContentBodyFields...)
				if e != nil {
					return e
				}
				var envelope types.Message
				if e = content.Decode(clean, &envelope); e != nil {
					return e
				}
				if e = w.protection.GuardPayload(hit.Source, func() error { return gateway.ReplaceStoredAnalysis(ctx, addresses, hit, envelope.Message) }); e != nil {
					return e
				}
				stored.Removed = true
				stored.After = fmt.Sprintf("%x", sha256.Sum256(clean))
				if e = ledger.CommitContentRetention(ctx, p.JobID, p, nil, stored); e != nil {
					return e
				}
			}
			return nil
		}); e != nil {
			return e
		}
	}
	after := ""
	var expected int64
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
			if source.Kind == "elasticsearch" {
				expected++
			}
		}
	}
	if count != expected {
		return fmt.Errorf("indexed source inventory changed")
	}
	return nil
}
