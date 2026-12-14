package application

import (
	"context"
	"encoding/json"
	"fmt"
)

type trapOverrideRequest struct {
	Scope     string `json:"scope"`
	RunID     string `json:"run_id"`
	FindingID string `json:"finding_id"`
	Site      string `json:"site"`
	Exempt    bool   `json:"exempt"`
	Revision  uint64 `json:"revision"`
	ID        string `json:"id"`
}

func (w *Workspace) handleTrapOverride(ctx context.Context, r *CrawlRecord, slot *crawlSlot, raw json.RawMessage) (interface{}, error) {
	var req trapOverrideRequest
	if e := json.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	if (len(req.FindingID) != 64 && req.Scope != "site") || req.Site == "" || (req.Scope != "" && req.Scope != "pattern" && req.Scope != "site") {
		return nil, fmt.Errorf("trap finding and site required")
	}
	input, _ := json.Marshal(req)
	return w.acceptWorkflow(r, slot, "trap_override", req.Revision, req.ID, Operation{Input: input})
}
func (w *Workspace) executeTrapOverride(ctx context.Context, r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req trapOverrideRequest
	if e := json.Unmarshal(op.Input, &req); e != nil {
		return e
	}
	if req.Scope == "site" {
		_, e := w.handleTraps(ctx, r, slot, "trap_restore", op.Input)
		return e
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	handled, e := w.withOriginFrontier(ctx, r, slot, req.RunID, func(resource interface{}, _ CrawlRun) error {
		owner, ok := resource.(interface {
			SetTrapPatternExempt(context.Context, string, string, bool) error
			ProjectReports(context.Context) (uint64, error)
		})
		if !ok {
			return fmt.Errorf("frontier does not support pattern trap overrides")
		}
		if e := owner.SetTrapPatternExempt(ctx, req.Site, req.FindingID, req.Exempt); e != nil {
			return e
		}
		for {
			debt, e := owner.ProjectReports(ctx)
			if e != nil || debt == 0 {
				return e
			}
			if e = ctx.Err(); e != nil {
				return e
			}
		}
	})
	if e != nil {
		return e
	}
	if !handled {
		return fmt.Errorf("frontier does not support pattern trap overrides")
	}
	return nil
}
