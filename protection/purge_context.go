package protection

import (
	"context"
	"fmt"
	"sync"
)

// Disabling a source cancels its outstanding destructive operation. Independent
// restricted quarantines and other lists retain their own enforcement.
func (p *Policy) PurgeContext(parent context.Context, id string) (context.Context, func(), error) {
	if id == "" {
		return nil, nil, ErrCancelled
	}
	return p.PurgeGroupContext(parent, []string{id})
}

// PurgeGroupContext registers one cancellation context for a shared physical
// pass. Cancelling any member stops the pass without allocating a goroutine for
// every incident. Individual records and their target sets remain independent.
func (p *Policy) PurgeGroupContext(parent context.Context, ids []string) (context.Context, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || wanted[id] {
			return nil, nil, fmt.Errorf("unique cleanup identities required")
		}
		wanted[id] = true
	}
	active := 0
	for _, i := range p.state.Incidents {
		if wanted[i.ID] && (i.State == "pending" || i.State == "running") {
			active++
		}
	}
	if len(wanted) == 0 || active != len(wanted) {
		return nil, nil, ErrCancelled
	}
	for id := range wanted {
		if p.purgeCancels[id] != nil {
			return nil, nil, fmt.Errorf("cleanup already running")
		}
	}
	ctx, cancel := context.WithCancel(parent)
	for id := range wanted {
		p.purgeCancels[id] = cancel
	}
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			cancel()
			p.mu.Lock()
			for id := range wanted {
				delete(p.purgeCancels, id)
			}
			p.mu.Unlock()
		})
	}, nil
}
