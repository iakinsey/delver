package protection

import (
	"context"
	"sync"
	"time"
)

// CleanupProgress describes physical maintenance independently of run lifecycle.
// Processed counts records in the current destination/phase, not deleted URLs.
type CleanupProgress struct {
	PhaseStarted time.Time `json:"phase_started"`
	Phase        string    `json:"phase"`
	Destination  string    `json:"destination,omitempty"`
	Processed    int64     `json:"processed"`
	Started      time.Time `json:"started"`
	Updated      time.Time `json:"updated"`
}
type cleanupReporterKey struct{}
type cleanupReporter struct {
	mu     sync.Mutex
	report func(int64)
}

func WithCleanupReporter(ctx context.Context, report func(int64)) context.Context {
	return context.WithValue(ctx, cleanupReporterKey{}, &cleanupReporter{report: report})
}
func CleanupScanned(ctx context.Context, n int64) {
	if r, ok := ctx.Value(cleanupReporterKey{}).(*cleanupReporter); ok {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.report(n)
	}
}

type CleanupStatus struct {
	ID       string           `json:"id"`
	State    string           `json:"state"`
	Error    string           `json:"error,omitempty"`
	Progress *CleanupProgress `json:"progress,omitempty"`
}

func (p *Policy) CleanupStatus() []CleanupStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := []CleanupStatus{}
	for n := len(p.state.Incidents) - 1; n >= 0 && len(out) < 100; n-- {
		i := p.state.Incidents[n]
		if i.Kind == "review" || i.State == "completed" || i.State == "cancelled" {
			continue
		}
		var progress *CleanupProgress
		if i.Cleanup != nil {
			v := *i.Cleanup
			progress = &v
		}
		out = append(out, CleanupStatus{ID: i.ID, State: i.State, Error: i.Error, Progress: progress})
	}
	return out
}

type cleanupObjectsKey struct{}

// Deleted queue deliveries carry the authoritative identities of their response
// objects. Startup reconciliation handles pre-existing unreferenced objects.
func WithCleanupObjects(ctx context.Context, remove func([]string) error) context.Context {
	return context.WithValue(ctx, cleanupObjectsKey{}, remove)
}
func CleanupObjects(ctx context.Context, keys []string) error {
	if remove, ok := ctx.Value(cleanupObjectsKey{}).(func([]string) error); ok {
		return remove(keys)
	}
	return nil
}
