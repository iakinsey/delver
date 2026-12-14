package application

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
)

const OriginFrontierBackend = "origin-first-v1"

// Schema 6 fences binaries that know only the legacy frontier. A backend
// marker must never be silently ignored, including in a historical run.
func originRegistryVersion(version int, records map[string]*CrawlRecord) (int, error) {
	for _, record := range records {
		if record == nil {
			continue
		}
		if expandedTrapDefinition(record.Definition) || record.Draft != nil && expandedTrapDefinition(*record.Draft) || expandedTrapPipeline(record.Expert) || expandedTrapPipeline(record.ExpertDraft) {
			version = max(version, 8)
		}
		for _, run := range record.Runs {
			if expandedTrapDefinition(run.Definition) || expandedTrapPipeline(run.Expert) {
				version = max(version, 8)
			}
			seenArchives := map[string]bool{}
			for _, name := range run.FrontierArchives {
				if !validFrontierArchiveName(name) || seenArchives[name] {
					return version, fmt.Errorf("invalid retired frontier reference")
				}
				seenArchives[name] = true
				version = max(version, 7)
			}
			if run.FrontierMigration != "" {
				version = max(version, 6)
			}
			switch run.FrontierBackend {
			case "":
			case OriginFrontierBackend:
				version = max(version, 6)
			default:
				return version, fmt.Errorf("unsupported frontier backend %q", run.FrontierBackend)
			}
		}
	}
	return version, nil
}

func expandedTrapDefinition(d CrawlDefinition) bool {
	return d.Strategy == "trap_survey" || d.Traps != nil && (d.Traps.Expanded.Version != 0 || d.Traps.Survey.PatternBudget != 0)
}
func expandedTrapPipeline(a *config.Application) bool {
	if a == nil {
		return false
	}
	if a.Config.Traps != nil && (a.Config.Traps.Expanded.Version != 0 || a.Config.Traps.Survey.PatternBudget != 0) {
		return true
	}
	for _, r := range a.Resources {
		var p struct {
			Strategy string `json:"strategy"`
			Traps    *struct {
				Expanded struct {
					Version int `json:"version"`
				} `json:"expanded"`
				Survey struct {
					PatternBudget int `json:"pattern_budget"`
				} `json:"survey"`
			} `json:"traps"`
		}
		if json.Unmarshal(r.Parameters, &p) == nil && (p.Strategy == "trap_survey" || p.Traps != nil && (p.Traps.Expanded.Version != 0 || p.Traps.Survey.PatternBudget != 0)) {
			return true
		}
	}
	return false
}

func validFrontierArchiveName(name string) bool {
	return strings.HasPrefix(name, "frontier-archive-") && len(name) == len("frontier-archive-")+64 && strings.Trim(strings.TrimPrefix(name, "frontier-archive-"), "0123456789abcdef") == ""
}

// CompileOriginCrawl prepares the selected backend through the same guided
// compiler. Migration activation is separate: compiling does not move or delete
// legacy state, replay seeds, or change saved definitions.
func CompileOriginCrawl(root, runID string, d CrawlDefinition) (config.Application, error) {
	app, err := compileCrawl(root, runID, d, false)
	if err != nil {
		return app, err
	}
	app, err = originPipeline(root, d, app)
	if err != nil {
		return app, err
	}
	return prepareApplication(app)
}

func originPipeline(root string, d CrawlDefinition, app config.Application) (config.Application, error) {
	if err := d.History.Resolve(); err != nil {
		return app, err
	}
	// Retain the existing guided settings in the native resource; preparation
	// still validates network, protection and worker capabilities centrally.
	cacheBudget := d.RequestQueueCacheMB
	if cacheBudget == 0 {
		cacheBudget = 64
	}
	if cacheBudget < 16 || cacheBudget > 1024 {
		return app, fmt.Errorf("request queue cache must be between 16 and 1024 MiB")
	}
	revisit := frontier.Lifetime(0)
	if !d.Termination.WhenDrained {
		duration, err := time.ParseDuration(d.Revisit)
		if err != nil || duration <= 0 {
			return app, fmt.Errorf("revisit interval must be positive")
		}
		revisit = frontier.Lifetime(duration)
	}
	if app.Config.Fetch != nil && app.Config.Fetch.QueueHardLimit < 1 {
		return app, fmt.Errorf("origin frontier requires a positive request queue limit")
	}
	var resources []config.Resource
	for _, r := range app.Resources {
		switch r.Name {
		case "frontier":
			r.Name, r.Type = "legacy_frontier", "origin_backlog"
		case "requests":
			// Keep the old durable queue under a recovery-only name. Its wire messages
			// are admitted through an ordinary worker before its lease is acknowledged.
			old := r
			old.Name = "legacy_requests"
			resources = append(resources, old)
			r.Type = "origin_frontier"
			r.Parameters, _ = json.Marshal(map[string]interface{}{"path": filepath.Join(root, "origin-frontier"), "strategy": d.Strategy, "shards": 4, "max_pending": 100000, "history_bytes": 64 << 20, "cache_budget_mb": cacheBudget, "retention": d.Retention, "revisit_after": revisit, "max_dispatches": d.Termination.MaxRequests})
		}
		resources = append(resources, r)
	}
	app.Resources = resources
	workers := make([]config.Worker, 0, len(app.Workers)+2)
	for _, w := range app.Workers {
		switch w.Type {
		case "frontier_admission":
			w.Type = "frontier_next_admission"
			w.Parameters = json.RawMessage(`{"frontier":"requests"}`)
		case "composite_extractor":
			var p map[string]json.RawMessage
			if err := json.Unmarshal(w.Parameters, &p); err != nil {
				return app, err
			}
			delete(p, "transformer_queue")
			p["frontier"] = json.RawMessage(`"requests"`)
			for key, value := range map[string]interface{}{"scope": d.Scope, "max_depth": d.MaxDepth, "max_hops": d.MaxHops, "allow_pattern": d.AllowPattern, "deny_pattern": d.DenyPattern, "path": filepath.Join(root, "results.jsonl"), "history": d.History} {
				p[key], _ = json.Marshal(value)
			}
			w.Type = "frontier_next_processor"
			w.Outbox = ""
			w.Parameters, _ = json.Marshal(p)
		case "frontier_accumulator":
			// Drain any analyses saved by the previous binary using the same native
			// analysis/report path. The legacy results queue is drained independently.
			w.Type = "frontier_next_discovery"
			w.Parameters, _ = json.Marshal(map[string]interface{}{"frontier": "requests", "scope": d.Scope, "max_depth": d.MaxDepth, "max_hops": d.MaxHops, "allow_pattern": d.AllowPattern, "deny_pattern": d.DenyPattern, "repair_legacy_redirects": true})
		case "frontier_publisher", "frontier_cleanup":
			continue
		}
		workers = append(workers, w)
	}
	workers = append(workers,
		config.Worker{Name: "route_discoveries", Type: "frontier_next_routing", Count: 4, Manager: "job", Interval: time.Second, Parameters: json.RawMessage(`{"frontier":"requests"}`)},
		config.Worker{Name: "recover_requests", Type: "frontier_next_admission", Inbox: "legacy_requests", Outbox: "fetched", Count: 1, Manager: "worker", Parameters: json.RawMessage(`{"frontier":"requests","recovery":true}`)},
		config.Worker{Name: "project_reports", Type: "frontier_next_projection", Count: 1, Manager: "job", Interval: time.Second, Parameters: json.RawMessage(`{"frontier":"requests","bulk_poll":false}`)},
		config.Worker{Name: "recover_frontier", Type: "origin_backlog", Count: 1, Manager: "job", Interval: 100 * time.Millisecond, Parameters: json.RawMessage(`{"source":"legacy_frontier","frontier":"requests","limit":100000}`)},
	)
	app.Workers = workers
	return app, nil
}
