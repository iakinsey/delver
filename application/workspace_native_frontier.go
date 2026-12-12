package application

import (
	"context"
	"fmt"
	"io"
)

// The caller owns slot.mu. Borrow the existing runtime resource under its
// lifetime lock, or open the saved native resource without starting workers.
// Optional administrative capabilities do not alter worker or queue interfaces.
func (w *Workspace) withOriginFrontier(ctx context.Context, r *CrawlRecord, slot *crawlSlot, runID string, fn func(interface{}, CrawlRun) error) (bool, error) {
	return w.withOriginResource(ctx, r, slot, runID, "origin_frontier", "requests", fn)
}

func (w *Workspace) withOriginResource(ctx context.Context, r *CrawlRecord, slot *crawlSlot, runID, resourceType, resourceName string, fn func(interface{}, CrawlRun) error) (bool, error) {
	w.mu.Lock()
	var selected *CrawlRun
	if w.records[r.ID] != r || r.Deletion != nil {
		w.mu.Unlock()
		return true, fmt.Errorf("crawl unavailable")
	}
	for _, run := range r.Runs {
		if runID == "" || run.ID == runID {
			copy := run
			selected = &copy
		}
	}
	w.mu.Unlock()
	if selected == nil {
		return true, fmt.Errorf("run required")
	}
	if selected.FrontierBackend != OriginFrontierBackend {
		return false, nil
	}
	if selected.FrontierMigration != "" {
		return true, fmt.Errorf("frontier migration incomplete")
	}
	if slot.supervisor != nil && slot.supervisor.runID == selected.ID && slot.supervisor.control != nil {
		c := slot.supervisor.control
		c.storageMu.RLock()
		c.mu.Lock()
		var native interface{}
		if c.prepared != nil {
			native = c.prepared.resources[resourceName]
		}
		c.mu.Unlock()
		if native != nil {
			defer c.storageMu.RUnlock()
			return true, fn(native, *selected)
		}
		c.storageMu.RUnlock()
	}
	app, err := prepareRunPipeline(w.runRoot(r.ID, selected.ID), *selected)
	if err != nil {
		return true, err
	}
	app.Config.HTTPClient.Protection = w.protection
	for _, res := range app.Resources {
		if res.Type != resourceType || res.Name != resourceName {
			continue
		}
		registryMutex.RLock()
		factory := resourceFactories[res.Type]
		registryMutex.RUnlock()
		if factory == nil {
			return true, fmt.Errorf("origin frontier constructor is not registered")
		}
		owner, err := factory(ctx, res.Parameters, RuntimeDependencies{Configuration: app.Config})
		if err != nil {
			return true, err
		}
		closer, ok := owner.(io.Closer)
		if !ok {
			return true, fmt.Errorf("origin frontier does not declare resource ownership")
		}
		defer closer.Close()
		return true, fn(owner, *selected)
	}
	return true, fmt.Errorf("native frontier resource unavailable")
}
