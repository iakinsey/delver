package protection

import (
	"errors"
	"sync"
)

// PrepareWriteGuard binds an immutable set of URL references to a short-lived
// operation. Each invocation still registers a write against the CURRENT
// policy. Matching is reused only while the immutable policy index is identical;
// activation, blocking, unavailability, and write draining retain GuardMany's
// existing behavior. No admission remains registered between invocations.
func (p *Policy) PrepareWriteGuard(uris []string) func(func() error) error {
	if p == nil {
		return func(fn func() error) error { return fn() }
	}
	refs := make([]string, 0, len(uris))
	seen := make(map[string]struct{}, min(len(uris), 1024))
	for _, raw := range uris {
		if _, duplicate := seen[raw]; duplicate {
			continue
		}
		if len(seen) < 1024 {
			seen[raw] = struct{}{}
		}
		refs = append(refs, raw)
	}
	var mu sync.Mutex
	var cached *policyIndex
	var initialized, blocked bool
	return func(fn func() error) error {
		var id uint64
		for {
			index := p.current.Load()
			mu.Lock()
			if !initialized || cached != index {
				blocked = false
				if index != nil && !index.unavailable {
					for _, raw := range refs {
						if raw != "" && len(matchIndex(raw, index)) > 0 {
							blocked = true
							break
						}
					}
				}
				cached = index
				initialized = true
			}
			denied := blocked
			mu.Unlock()
			var err error
			id, err = p.registerWrite(index, denied)
			if errors.Is(err, ErrChanged) {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
		defer p.releaseRegisteredWrite(id)
		return fn()
	}
}
func (p *Policy) releaseRegisteredWrite(id uint64) {
	p.mu.Lock()
	delete(p.writes, id)
	close(p.writesChanged)
	p.writesChanged = make(chan struct{})
	p.mu.Unlock()
}
