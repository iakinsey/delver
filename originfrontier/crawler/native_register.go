package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/worker"
)

// RegisterNative installs only the selected durable backend and its ordinary
// workers. It does not register the RAM, alternative-engine or delivery-journal
// experiments used by the private diagnostic executable.
func RegisterNative() {
	application.RegisterResourceWithRuntime("origin_frontier_archive", openNativeArchive, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	application.RegisterResourceWithRuntime("origin_frontier", openNativeResource, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	registerPipelineWorkers(false)
	application.RegisterWorkerWithRuntime("frontier_next_routing", func(ctx context.Context, raw json.RawMessage, resources map[string]interface{}, deps application.RuntimeDependencies) (worker.Worker, error) {
		var params struct {
			Frontier string `json:"frontier"`
		}
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		q, ok := resources[params.Frontier].(*next.PagedQueue)
		if !ok {
			return nil, errors.New("native paged frontier required")
		}
		if err := q.EnableDedicatedRouting(); err != nil {
			return nil, err
		}
		return &Routing{Queue: q}, nil
	}, application.ContentMetadataOnly, application.ProtectionMetadataOnly)

	application.RegisterResourceWithRuntime("origin_backlog", openBacklogResource, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	application.RegisterWorkerWithRuntime("origin_backlog", func(ctx context.Context, raw json.RawMessage, resources map[string]interface{}, deps application.RuntimeDependencies) (worker.Worker, error) {
		var params struct {
			Source   string `json:"source"`
			Frontier string `json:"frontier"`
			Limit    int    `json:"limit"`
		}
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		source, ok := resources[params.Source].(*backlogResource)
		if !ok {
			return nil, errors.New("legacy migration source required")
		}
		target, ok := resources[params.Frontier].(*next.PagedQueue)
		if !ok || params.Limit < 1 {
			return nil, errors.New("native migration target and capacity required")
		}
		return &Backlog{Source: source.source, Target: target, Capacity: target, Limit: params.Limit}, nil
	}, application.ContentMetadataOnly, application.ProtectionMetadataOnly)
}

type backlogResource struct{ source *frontier.MigrationSource }

func openBacklogResource(_ context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
	var params frontier.StoreParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	if params.Path == "" || deps.Configuration.HTTPClient.Protection == nil {
		return nil, errors.New("legacy source path and protection required")
	}
	if _, err := os.Stat(params.Path); os.IsNotExist(err) {
		return &backlogResource{}, nil
	} else if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(params.Path, "MANIFEST")); err != nil {
		return nil, err
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		return nil, err
	}
	source.SetProtection(deps.Configuration.HTTPClient.Protection)
	return &backlogResource{source: source}, nil
}

func (r *backlogResource) Close() error {
	if r.source != nil {
		return r.source.Close()
	}
	return nil
}
func (r *backlogResource) SetProtection(p *protection.Policy) {
	if r.source != nil {
		r.source.SetProtection(p)
	}
}
func (r *backlogResource) Counts() (map[string]int64, error) {
	if r.source != nil {
		return r.source.Counts()
	}
	return map[string]int64{}, nil
}
func (r *backlogResource) FrontierResource() {}
func (r *backlogResource) ReclaimLegacy(ctx context.Context) (frontier.ReclamationStats, bool, error) {
	if r.source == nil {
		return frontier.ReclamationStats{}, false, nil
	}
	before := r.source.ReclamationStats()
	if err := r.source.Reclaim(ctx); err != nil {
		return frontier.ReclamationStats{}, true, err
	}
	after := r.source.ReclamationStats()
	if after.Running {
		return after, true, errors.New("legacy reclamation already active")
	}
	return frontier.ReclamationStats{Passes: after.Passes - before.Passes, Files: after.Files - before.Files, ReclaimedBytes: after.ReclaimedBytes - before.ReclaimedBytes, DurationNS: after.DurationNS - before.DurationNS, BeforeBytes: after.BeforeBytes, AfterBytes: after.AfterBytes, Next: after.Next}, true, nil
}
func (r *backlogResource) RestoreTrap(ctx context.Context, site string) error {
	if r.source != nil {
		return r.source.RestoreTrap(ctx, site)
	}
	return nil
}
func (r *backlogResource) PurgeMatching(ctx context.Context, match func(string) bool) error {
	if r.source != nil {
		return r.source.PurgeMatching(ctx, match)
	}
	return nil
}
func (r *backlogResource) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	if r.source != nil {
		return r.source.VerifyNoMatches(ctx, match)
	}
	return nil
}

func openNativeResource(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
	var p struct {
		Path          string                `json:"path"`
		Strategy      next.Strategy         `json:"strategy"`
		Shards        int                   `json:"shards"`
		MaxPending    int                   `json:"max_pending"`
		MaxDispatches int64                 `json:"max_dispatches,omitempty"`
		HistoryBytes  int                   `json:"history_bytes"`
		CacheBudgetMB int                   `json:"cache_budget_mb"`
		Retry         *frontier.RetryPolicy `json:"retry,omitempty"`
		Retention     *frontier.Retention   `json:"retention,omitempty"`
		RevisitAfter  *frontier.Lifetime    `json:"revisit_after,omitempty"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p.Path == "" || p.MaxPending < 1 {
		return nil, errors.New("native frontier path and positive pending capacity required")
	}
	switch p.Strategy {
	case next.BreadthFirst, next.DepthFirst, next.HostDiverse, next.Adaptive, next.TrapSurvey:
	default:
		return nil, errors.New("unsupported native traversal strategy")
	}
	if p.CacheBudgetMB != 0 && (p.CacheBudgetMB < 16 || p.CacheBudgetMB > 1024) {
		return nil, errors.New("request queue cache must be between 16 and 1024 MiB")
	}
	if p.Retention != nil {
		if err := p.Retention.Validate(); err != nil {
			return nil, err
		}
	}
	if p.RevisitAfter != nil && *p.RevisitAfter < 0 {
		return nil, errors.New("revisit interval must be nonnegative")
	}
	if p.Retry != nil {
		if err := p.Retry.Validate(); err != nil {
			return nil, err
		}
	}
	if p.Shards == 0 {
		p.Shards = 4
	}
	if p.HistoryBytes == 0 {
		p.HistoryBytes = 64 << 20
	}
	client := deps.Configuration.HTTPClient
	if client.Protection == nil {
		return nil, errors.New("native frontier requires workspace protection")
	}
	receiver, ok := deps.Reporter.(*report.Store)
	owned := false
	if !deps.FrontierRestore && (!ok || receiver == nil) {
		// Closed-run cleanup uses the same constructor with no live reporter.
		// Open its existing ledger; never create/import history during cleanup.
		path := deps.Configuration.API.OperationsPath
		if deps.Reporter != nil || path == "" {
			return nil, errors.New("native frontier requires the durable report ledger")
		}
		path += ".report.sqlite"
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		var err error
		receiver, err = report.Open(path, false)
		if err != nil {
			return nil, err
		}
		active, err := receiver.NativeURLAccountingActive(ctx)
		if err != nil || !active {
			receiver.Close()
			return nil, errors.Join(errors.New("native cleanup requires a completed accounting migration"), err)
		}
		owned = true
	}
	success := false
	defer func() {
		if owned && !success {
			receiver.Close()
		}
	}()
	options := next.ReadyQueueOptions{MaxDispatches: p.MaxDispatches, Key: p.Path, SynchronousGraph: client.RestrictedPurgeDepth > 0, CacheBudgetMB: p.CacheBudgetMB, Strategy: p.Strategy, MaxPending: p.MaxPending, HistoryBytes: p.HistoryBytes, ResidentHeads: true, NativeURLAccounting: true, NativeSourceRouting: true, Policy: client.Protection, Extensions: client.ExcludedExtensions, AllowedHostSuffixes: client.AllowedHostSuffixes, Traps: deps.Configuration.Traps, RepeatedPages: deps.Configuration.RepeatedPages}
	if p.Retention != nil || p.RevisitAfter != nil {
		settings := next.LifecyclePolicy{}
		if p.Retention != nil {
			settings.CompletedFor = time.Duration(p.Retention.CompletedFor)
			settings.FailedFor = time.Duration(p.Retention.FailedFor)
			settings.DedupFor = time.Duration(p.Retention.DedupFor)
			settings.CleanupInterval = time.Duration(p.Retention.CleanupInterval)
			settings.CleanupBatchSize = p.Retention.CleanupBatchSize
		}
		if p.RevisitAfter != nil {
			settings.RevisitAfter = time.Duration(*p.RevisitAfter)
		}
		options.Lifecycle = &settings
	}
	options.Retry = p.Retry
	if policy := deps.Configuration.Fetch; policy != nil {
		if options.Retry == nil {
			options.Retry = &frontier.RetryPolicy{Share: policy.RetryShare, Limit: client.MaxRetries, Base: flow.Duration(client.RetryDelay), Maximum: flow.Duration(client.RetryMaxDelay), FailureThreshold: policy.FailureThreshold, HostCooldown: policy.HostCooldown, HostCooldownMax: policy.HostCooldownMax, ProbeInterval: policy.RecoveryProbeInterval}
		}
		options.Backoff = &next.OriginBackoff{Failures: policy.FailureThreshold, Base: policy.HostCooldown.Value(), Maximum: policy.HostCooldownMax.Value()}
	}
	q, err := next.OpenSpineQueue(ctx, p.Path, options, p.Shards)
	if err != nil {
		return nil, err
	}
	if !deps.FrontierRestore {
		if owned {
			err = q.BindCleanupReportProjectionContext(ctx, receiver)
		} else {
			err = q.BindReportProjectionContext(ctx, receiver)
		}
		if err != nil {
			q.Close()
			return nil, err
		}
	}
	success = true
	if owned {
		return &nativeQueueWithReport{PagedQueue: q, reporter: receiver}, nil
	}
	return q, nil
}

type nativeQueueWithReport struct {
	*next.PagedQueue
	reporter *report.Store
}

func (q *nativeQueueWithReport) Start() error {
	return errors.New("closed cleanup resource cannot execute requests")
}

func (q *nativeQueueWithReport) Close() error {
	return errors.Join(q.PagedQueue.Close(), q.reporter.Close())
}

func (q *nativeQueueWithReport) Stop() error { return q.Close() }
