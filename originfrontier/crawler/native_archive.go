package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"

	"github.com/iakinsey/delver/application"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
)

// A retired resource owns no worker queue and never binds a report receiver.
// Construction is cheap; the owning cleanup operation opens it only when a
// purge or verification is requested. All fingerprints and receipts survive.
type nativeArchive struct {
	mu                      sync.Mutex // Administrative lifetime only; no fetch/selection uses an archive.
	path, source, operation string
	budget                  int
	policy                  *protection.Policy
	queue                   *next.PagedQueue
}

func openNativeArchive(_ context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
	var p struct {
		Path, Source, Operation string
		CacheBudgetMB           int `json:"cache_budget_mb"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(p.Path) || filepath.Clean(p.Path) != p.Path || deps.Configuration.HTTPClient.Protection == nil {
		return nil, errors.New("owned archive path and current protection required")
	}
	if p.CacheBudgetMB == 0 {
		p.CacheBudgetMB = 64
	}
	if p.CacheBudgetMB < 16 || p.CacheBudgetMB > 1024 {
		return nil, errors.New("archive cache must be between 16 and 1024 MiB")
	}
	return &nativeArchive{path: p.Path, source: p.Source, operation: p.Operation, budget: p.CacheBudgetMB, policy: deps.Configuration.HTTPClient.Protection}, nil
}
func (a *nativeArchive) SetProtection(p *protection.Policy) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.policy = p
	if a.queue != nil {
		a.queue.SetProtection(p)
	}
}
func (a *nativeArchive) Retire(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.queue != nil {
		return errors.New("close archive inspection before relocating")
	}
	_, err := next.RetireClosedSpineLayout(ctx, a.source, a.path, a.operation)
	return err
}
func (a *nativeArchive) owner(ctx context.Context) (*next.PagedQueue, error) {
	if a.queue != nil {
		return a.queue, nil
	}
	layout, err := next.ReadLayout(filepath.Join(a.path, "ownership.json"))
	if err != nil {
		return nil, err
	}
	for _, shard := range layout.Shards {
		if filepath.Dir(shard.Path) != a.path {
			return nil, errors.New("archive shard lies outside its owner")
		}
	}
	q, err := next.OpenSpineArchiveQueue(ctx, a.path, next.ReadyQueueOptions{Key: a.path, Strategy: next.BreadthFirst, MaxPending: 1024, HistoryBytes: 1 << 20, CacheBudgetMB: a.budget, NativeURLAccounting: true, NativeSourceRouting: true, Policy: a.policy}, len(layout.Shards))
	if err != nil {
		return nil, err
	}
	a.queue = q
	return q, nil
}
func (a *nativeArchive) PurgeMatching(ctx context.Context, match func(string) bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	q, err := a.owner(ctx)
	if err != nil {
		return err
	}
	return q.PurgeMatching(ctx, match)
}
func (a *nativeArchive) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	q, err := a.owner(ctx)
	if err != nil {
		return err
	}
	return q.VerifyNoMatches(ctx, match)
}
func (a *nativeArchive) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.queue == nil {
		return nil
	}
	err := a.queue.Close()
	a.queue = nil
	return err
}
