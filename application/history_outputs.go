package application

import (
	"encoding/json"
	"path/filepath"

	"github.com/iakinsey/delver/config"
)

// Keep legacy source names stable for saved import checkpoints. A native live
// processor is an additional history source only when no legacy sink owns the
// same physical path; replaying one file under two aliases can duplicate legacy
// records that lack delivery identities.
func historyOutputWorkers(app config.Application) []config.Worker {
	var outputs []config.Worker
	seen := map[string]bool{}
	for _, kind := range []string{"jsonl_sink", "frontier_next_processor"} {
		for _, worker := range app.Workers {
			if worker.Type != kind {
				continue
			}
			var params struct{ Path string }
			if json.Unmarshal(worker.Parameters, &params) != nil || params.Path == "" {
				continue
			}
			key := filepath.Clean(params.Path)
			if !seen[key] {
				outputs = append(outputs, worker)
				seen[key] = true
			}
		}
	}
	return outputs
}
