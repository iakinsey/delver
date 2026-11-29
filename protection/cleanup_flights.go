package protection

import (
	"context"
	"time"
)

// WaitMatching joins only affected work; unrelated requests keep their permits.
func (p *Policy) WaitMatching(ctx context.Context, match func(string) bool) error {
	timer := time.NewTicker(20 * time.Millisecond)
	defer timer.Stop()
	for {
		p.mu.RLock()
		busy := false
		for _, flight := range p.flights {
			if match(flight.uri) {
				busy = true
				break
			}
		}
		p.mu.RUnlock()
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}
