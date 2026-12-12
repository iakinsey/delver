package frontiercodec

import "github.com/iakinsey/delver/flow"

// Reuse the application resource hook and measured synchronous engine adapter.
// No second metrics service or worker/message contract is introduced.
func (s *ResidentFrontier) SetFlow(controller *flow.Controller) {
	if controller == nil {
		return
	}
	s.lab.observer.Store(controller)
	for _, shard := range s.lab.shards {
		shard.mu.Lock()
		shard.write.Lock()
		if !s.lab.closed.Load() && !s.lab.fenced.Load() {
			engine := shard.engine
			if measured, ok := engine.(*measuredWorkerEngine); ok {
				engine = measured.Engine
			}
			shard.engine = &measuredWorkerEngine{Engine: engine, controller: controller}
		}
		shard.write.Unlock()
		shard.mu.Unlock()
	}
}
