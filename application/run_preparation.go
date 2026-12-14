package application

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/util"
	"path/filepath"
	"strings"
)

// Both input forms converge here before a run is opened or continued.
func prepareRunPipeline(root string, run CrawlRun) (config.Application, error) {
	if run.FrontierMigration != "" {
		return config.Application{}, fmt.Errorf("frontier migration %s must finish before this run can start", run.FrontierMigration)
	}
	if run.FrontierBackend != "" && run.FrontierBackend != OriginFrontierBackend {
		return config.Application{}, fmt.Errorf("unsupported frontier backend %q", run.FrontierBackend)
	}
	if run.Expert == nil {
		if run.Definition.Strategy == "trap_survey" && run.FrontierBackend != OriginFrontierBackend {
			return config.Application{}, fmt.Errorf("trap survey requires an origin-first frontier; migrate this run before changing strategy")
		}
		app, err := compileCrawl(root, run.ID, run.Definition, true)
		if err != nil {
			return app, err
		}
		if run.FrontierBackend == OriginFrontierBackend {
			app, err = originPipeline(root, run.Definition, app)
			if err != nil {
				return app, err
			}
		}
		app, err = prepareApplication(app)
		if err != nil {
			return app, err
		}
		if run.Continued > 0 {
			return continuationPipeline(app)
		}
		return app, nil
	}
	app, err := prepareApplication(*run.Expert)
	if err != nil {
		return app, err
	}
	if !run.Legacy {
		app = relocatePipeline(app, root)
	}
	if run.FrontierBackend == OriginFrontierBackend {
		if err := validateNativeRunStorage(root, app); err != nil {
			return app, err
		}
	}
	if run.Continued > 0 {
		return continuationPipeline(app)
	}
	return expertRuntimeControls(app, effectiveTermination(run))
}

// Expert editing retains the native run's owned storage. It must not turn a
// backend marker into permission to replace the frontier with a custom queue.
func validateNativeRunStorage(root string, app config.Application) error {
	for _, resource := range app.Resources {
		if resource.Name != "requests" {
			continue
		}
		var params struct{ Path string }
		if resource.Type != "origin_frontier" || json.Unmarshal(resource.Parameters, &params) != nil || params.Path != filepath.Join(root, "origin-frontier") {
			return fmt.Errorf("native run requires its owned origin_frontier requests resource")
		}
		return nil
	}
	return fmt.Errorf("native run requires its owned origin_frontier requests resource")
}

// prepareApplication is shared by decoded custom pipelines and guided compilation.
// Preserve opaque resource parameters as RawMessage, including large integers.
// Global policy is inherited by factories at execution, not copied into saved
// resource parameters, so removing a global rule cannot leave a stale local copy.
func prepareApplication(app config.Application) (config.Application, error) {
	extensions, err := util.NormalizeExtensions(strings.Join(app.Config.HTTPClient.ExcludedExtensions, ","))
	if err != nil {
		return app, err
	}
	app.Config.HTTPClient.ExcludedExtensions = extensions
	app.Resources = append([]config.Resource(nil), app.Resources...)
	for i, r := range app.Resources {
		if r.Type == "crawl_queue" || r.Type == "origin_frontier" {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(r.Parameters, &fields); err != nil {
				return app, err
			}
			if fields == nil {
				fields = map[string]json.RawMessage{}
			}
			var budget int
			if raw, ok := fields["cache_budget_mb"]; ok {
				if err := json.Unmarshal(raw, &budget); err != nil {
					return app, err
				}
			}
			if budget == 0 {
				fields["cache_budget_mb"] = json.RawMessage("64")
				app.Resources[i].Parameters, _ = json.Marshal(fields)
			} else if budget < 16 || budget > 1024 {
				return app, fmt.Errorf("request queue cache must be between 16 and 1024 MiB")
			}
			continue
		}
		if r.Type != "frontier_store" {
			continue
		}
		var fields map[string]json.RawMessage
		if len(r.Parameters) > 0 {
			if err := json.Unmarshal(r.Parameters, &fields); err != nil {
				return app, err
			}
		}
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
		var local []string
		if raw, ok := fields["excluded_extensions"]; ok {
			if err := json.Unmarshal(raw, &local); err != nil {
				return app, err
			}
		}
		all, err := util.NormalizeExtensions(strings.Join(local, ","))
		if err != nil {
			return app, err
		}
		if len(all) > 0 {
			fields["excluded_extensions"], _ = json.Marshal(all)
			app.Resources[i].Parameters, _ = json.Marshal(fields)
		}
	}
	prepared, err := prepareContentPolicy(app)
	if err != nil {
		return app, err
	}
	return prepared, Validate(prepared)
}

// Workspace previews and saves apply the same protection bounds as startup.
func (w *Workspace) compileCrawl(root, runID string, d CrawlDefinition, backend ...string) (config.Application, error) {
	app, e := compileCrawl(root, runID, d, false)
	if e != nil {
		return app, e
	}
	app.Config.HTTPClient.Protection = w.protection
	selected := defaultGuidedFrontierBackend()
	if len(backend) > 0 {
		selected = backend[0]
	}
	if d.Strategy == "trap_survey" && selected != OriginFrontierBackend {
		return app, fmt.Errorf("trap survey requires an origin-first frontier; migrate this run before changing strategy")
	}
	if selected == OriginFrontierBackend {
		app, e = originPipeline(root, d, app)
		if e != nil {
			return app, e
		}
		return prepareApplication(app)
	}
	return prepareApplication(app)
}

// Embedded applications that do not register the native bundle keep their own
// constructors. Existing runs always use their saved backend, including legacy.
func defaultGuidedFrontierBackend() string {
	registryMutex.RLock()
	defer registryMutex.RUnlock()
	for _, kind := range []string{"origin_frontier", "origin_backlog", "origin_frontier_archive"} {
		if resourceFactories[kind] == nil {
			return ""
		}
	}
	for _, kind := range []string{"frontier_next_admission", "frontier_next_processor", "frontier_next_discovery", "frontier_next_projection", "frontier_next_routing", "origin_backlog"} {
		if workerFactories[kind] == nil {
			return ""
		}
	}
	return OriginFrontierBackend
}

func guidedRunBackend(r *CrawlRecord) string {
	if len(r.Runs) > 0 {
		return r.Runs[len(r.Runs)-1].FrontierBackend
	}
	return defaultGuidedFrontierBackend()
}

// A new expert pipeline may come from the guided native preview. Like ordinary
// custom storage relocation, give that empty frontier an application-owned run
// location, preserving every other parameter as raw JSON. Existing runs never
// pass through this allocation path.
func prepareNewRunBackend(root string, run *CrawlRun) error {
	if run.Expert == nil {
		run.FrontierBackend = defaultGuidedFrontierBackend()
		return nil
	}
	app := *run.Expert
	app.Resources = append([]config.Resource(nil), app.Resources...)
	for i, resource := range app.Resources {
		if resource.Type != "origin_frontier" {
			continue
		}
		if resource.Name != "requests" || run.FrontierBackend != "" {
			return fmt.Errorf("native pipeline requires exactly one requests frontier")
		}
		var params map[string]json.RawMessage
		if err := json.Unmarshal(resource.Parameters, &params); err != nil {
			return err
		}
		if params == nil {
			params = map[string]json.RawMessage{}
		}
		params["path"], _ = json.Marshal(filepath.Join(root, "origin-frontier"))
		app.Resources[i].Parameters, _ = json.Marshal(params)
		run.FrontierBackend = OriginFrontierBackend
	}
	if run.FrontierBackend == OriginFrontierBackend {
		// Native live processing and legacy recovery can share one result file.
		// Pin shared paths before per-worker relocation can split that file into
		// two independent destinations. This runs only for an empty new run.
		counts := map[string]int{}
		for _, worker := range app.Workers {
			if worker.Type != "jsonl_sink" && worker.Type != "frontier_next_processor" {
				continue
			}
			var params struct{ Path string }
			if json.Unmarshal(worker.Parameters, &params) == nil && params.Path != "" {
				counts[params.Path]++
			}
		}
		app.Workers = append([]config.Worker(nil), app.Workers...)
		for i, worker := range app.Workers {
			if worker.Type != "jsonl_sink" && worker.Type != "frontier_next_processor" {
				continue
			}
			var params map[string]json.RawMessage
			if err := json.Unmarshal(worker.Parameters, &params); err != nil {
				return err
			}
			var path string
			if json.Unmarshal(params["path"], &path) != nil || counts[path] < 2 {
				continue
			}
			owned := filepath.Join(root, fmt.Sprintf("history-%x", sha256.Sum256([]byte(path))), filepath.Base(path))
			params["path"], _ = json.Marshal(owned)
			app.Workers[i].Parameters, _ = json.Marshal(params)
		}
	}
	run.Expert = &app
	return nil
}
