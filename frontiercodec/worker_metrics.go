package frontiercodec

import (
	"context"
	"errors"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
)

// SetFlow uses the application's existing resource instrumentation hook. The
// commit timer includes synchronous engine commit; worker timers still cover
// selection/maintenance preparation and ownership-lock waits.
func (s *WorkerStore) SetFlow(controller *flow.Controller) {
	if controller == nil {
		return
	}
	s.observer.Store(controller)
	s.lab.observer.Store(controller)
	if s.evidence != nil {
		s.evidence.SetFlow(controller)
	}
	s.lab.manifestMu.Lock()
	owners := append([]Owner(nil), s.lab.manifest.Owners...)
	s.lab.manifestMu.Unlock()
	for _, owner := range owners {
		shard := s.lab.shards[owner.Shard]
		shard.mu.Lock()
		shard.write.Lock()
		if s.lab.closed.Load() || s.lab.fenced.Load() || shard.owner != owner {
			s.storageFailure.Store(&workerStorageFailure{err: ErrStaleOwner})
		} else {
			e := shard.engine
			if observed, ok := e.(*measuredWorkerEngine); ok {
				e = observed.Engine
			}
			shard.engine = &measuredWorkerEngine{Engine: e, controller: controller}
		}
		shard.write.Unlock()
		shard.mu.Unlock()
	}
}

func (l *Lab) measureEvidence(name string, started time.Time) {
	if c := l.observer.Load(); c != nil {
		c.Measure(name, time.Since(started))
	}
}

type measuredWorkerEngine struct {
	Engine
	controller *flow.Controller
}

func (e *measuredWorkerEngine) Commit(ctx context.Context, changes []Mutation) error {
	started := time.Now()
	err := e.Engine.Commit(ctx, changes)
	e.controller.Measure("frontier_native_commit", time.Since(started))
	e.controller.Counter("storage_operations", 1)
	if err != nil {
		e.controller.Counter("storage_failures", 1)
	}
	return err
}

func (e *measuredWorkerEngine) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

// Names are drawn from the existing controller's fixed diagnostic allowlist.
func (s *WorkerStore) measurePhase(name string, started time.Time) {
	if c := s.observer.Load(); c != nil {
		c.Measure(name, time.Since(started))
	}
}

// Classify returned admission outcomes, not pre-policy candidate counts.
// Counters contain no destination identity and never grow with site count.
func (s *WorkerStore) measureDiscoveryAdmission(err error) {
	controller := s.observer.Load()
	if controller == nil {
		return
	}
	var name string
	switch {
	case err == nil:
		name = "publication_discovery_admission_accepted"
	case errors.Is(err, frontier.ErrCapacity):
		name = "publication_discovery_deferred_capacity"
	case errors.Is(err, frontier.ErrTrapExcluded):
		name = "publication_discovery_deferred_trap"
	case errors.Is(err, errPreparedEvidenceChanged):
		name = "publication_discovery_deferred_evidence"
	case errors.Is(err, frontier.ErrRejected), errors.Is(err, protection.ErrBlocked):
		name = "publication_discovery_policy_rejected"
	default:
		return // Storage/cancellation errors retain their existing diagnostics.
	}
	controller.Counter(name, 1)
}
