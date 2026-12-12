package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
)

func (w *Workspace) handleTraps(ctx context.Context, r *CrawlRecord, slot *crawlSlot, action string, raw json.RawMessage) (interface{}, error) {
	var req struct {
		RunID string `json:"run_id"`
		Site  string `json:"site"`
	}
	if e := json.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	w.mu.Lock()
	if w.records[r.ID] != r || r.Deletion != nil {
		w.mu.Unlock()
		return nil, fmt.Errorf("crawl unavailable")
	}
	runs := append([]CrawlRun(nil), r.Runs...)
	w.mu.Unlock()
	var selected *CrawlRun
	for _, run := range runs {
		if req.RunID == "" || run.ID == req.RunID {
			copy := run
			selected = &copy
		}
	}
	if selected == nil {
		return nil, fmt.Errorf("run required")
	}
	if selected.FrontierBackend == OriginFrontierBackend {
		if action == "trap_restore" {
			if req.Site == "" {
				return nil, fmt.Errorf("site required")
			}
			_, err := w.withOriginFrontier(ctx, r, slot, selected.ID, func(resource interface{}, _ CrawlRun) error {
				owner, ok := resource.(interface {
					SetTrapAllowed(context.Context, string) error
					ProjectReports(context.Context) (uint64, error)
				})
				if !ok {
					return fmt.Errorf("native frontier does not declare trap restoration support")
				}
				if err := owner.SetTrapAllowed(ctx, req.Site); err != nil {
					return err
				}
				for {
					debt, err := owner.ProjectReports(ctx)
					if err != nil || debt == 0 {
						return err
					}
				}
			})
			if err != nil {
				return nil, err
			}
			_, err = w.withOriginResource(ctx, r, slot, selected.ID, "origin_backlog", "legacy_frontier", func(resource interface{}, _ CrawlRun) error {
				owner, ok := resource.(interface {
					RestoreTrap(context.Context, string) error
				})
				if !ok {
					return fmt.Errorf("retired frontier does not declare trap restoration support")
				}
				return owner.RestoreTrap(ctx, req.Site)
			})
			if err != nil {
				return nil, err
			}
		}
		return w.nativeReportTrapDecisions(ctx, r.ID, *selected)
	}
	var store *frontier.Store
	if slot.supervisor != nil && slot.supervisor.runID == selected.ID && slot.supervisor.control != nil {
		c := slot.supervisor.control
		c.storageMu.RLock()
		defer c.storageMu.RUnlock()
		c.mu.Lock()
		if c.prepared != nil {
			for _, resource := range c.prepared.resources {
				if f, ok := resource.(*frontier.Store); ok {
					store = f
					break
				}
			}
		}
		c.mu.Unlock()
	}
	if store == nil {
		a, e := prepareRunPipeline(w.runRoot(r.ID, selected.ID), *selected)
		if e != nil {
			return nil, e
		}
		for _, res := range a.Resources {
			if res.Type == "frontier_store" {
				var p frontier.StoreParams
				if e = json.Unmarshal(res.Parameters, &p); e != nil {
					return nil, e
				}
				store, e = frontier.OpenStore(p)
				if e != nil {
					return nil, e
				}
				store.SetProtection(w.protection)
				defer store.Close()
				break
			}
		}
	}
	if store == nil {
		return nil, fmt.Errorf("crawl has no supported frontier")
	}
	if action == "trap_restore" {
		if req.Site == "" {
			return nil, fmt.Errorf("site required")
		}
		if e := store.RestoreTrap(ctx, req.Site); e != nil {
			return nil, e
		}
		if e := store.DrainParked(ctx, 128); e != nil {
			return nil, e
		}
	}
	return store.TrapDecisions(ctx)
}

// Native owners project decisions in the same durable stream as report rows.
// Reading Network filters never opens a frontier or waits on its storage owner.
func (w *Workspace) nativeReportTrapDecisions(ctx context.Context, crawlID string, run CrawlRun) ([]frontier.TrapDecision, error) {
	store, err := report.Open(savedRunReportPath(w.runRoot(crawlID, run.ID), run), false)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	store.SetProtection(w.protection)
	decisions := []frontier.TrapDecision{}
	cursor := ""
	for {
		rows, next, err := store.ReadTrapDecisions(ctx, cursor, 128)
		if err != nil {
			return nil, err
		}
		decisions = append(decisions, rows...)
		if next == cursor {
			return decisions, nil
		}
		cursor = next
	}
}

// reportTrapSites loads active exclusions for exactly the selected run.
func (w *Workspace) reportTrapSites(ctx context.Context, r *CrawlRecord, slot *crawlSlot, runID string) ([]string, error) {
	input, err := json.Marshal(struct {
		RunID string `json:"run_id"`
	}{runID})
	if err != nil {
		return nil, err
	}
	result, err := w.handleTraps(ctx, r, slot, "trap_decisions", input)
	if err != nil {
		return nil, err
	}
	decisions := result.([]frontier.TrapDecision)
	sites := make([]string, 0, len(decisions))
	for _, decision := range decisions {
		sites = append(sites, decision.Site)
	}
	return sites, nil
}
