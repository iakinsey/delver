package crawler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/history"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/originfrontier/delivery"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"github.com/iakinsey/delver/worker/extractor"
)

// RegisterRAMDiagnostic is invoked only by the separate, loopback-confined
// experiment executable. It never replaces a production constructor.
func RegisterRAMDiagnostic(spec capture.Spec) {
	// This constructor catalog belongs only to the isolated executable. A
	// command owner, not a global write mutex, serializes hub creation.
	type hubResult struct {
		hub *delivery.Hub
		err error
	}
	type hubRequest struct {
		path   string
		engine string
		reply  chan hubResult
	}
	hubs := make(chan hubRequest)
	go func() {
		open := map[string]*delivery.Hub{}
		for request := range hubs {
			h := open[request.path]
			var err error
			if h == nil || h.IsClosed() {
				if request.engine == "sequential" {
					h, err = delivery.OpenLog(request.path)
				} else {
					h, err = delivery.Open(request.path)
				}
				if err == nil {
					open[request.path] = h
				}
			}
			request.reply <- hubResult{h, err}
		}
	}()
	application.RegisterResourceWithRuntime("frontier_next_delivery", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		var p struct {
			Path, Name  string
			Engine      string `json:"engine"`
			MaxSize     int    `json:"max_size"`
			MaxAttempts int    `json:"max_attempts"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(filepath.Clean(p.Path), "/var/lib/delver-experiments/") {
			return nil, errors.New("delivery journal requires isolated storage")
		}
		client := deps.Configuration.HTTPClient
		if deps.Configuration.RetainTextContent || client.Protection == nil || !client.RequireProxy || client.Socks5Url == "" {
			return nil, errors.New("diagnostic protection and retention restrictions required")
		}
		r := hubRequest{path: p.Path, engine: p.Engine, reply: make(chan hubResult, 1)}
		select {
		case hubs <- r:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		answer := <-r.reply
		if answer.err != nil {
			return nil, answer.err
		}
		return answer.hub.Queue(p.Name, p.MaxSize, p.MaxAttempts, client.Protection)
	}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	application.RegisterResourceWithRuntime("frontier_next_sharded_delivery", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		var p struct {
			Path, Name  string
			Shards      int `json:"shards"`
			MaxSize     int `json:"max_size"`
			MaxAttempts int `json:"max_attempts"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if p.Shards != 1 && p.Shards != 2 && p.Shards != 4 && p.Shards != 8 {
			return nil, errors.New("invalid private journal shard count")
		}
		if !strings.HasPrefix(filepath.Clean(p.Path), "/var/lib/delver-experiments/") {
			return nil, errors.New("private journal path required")
		}
		client := deps.Configuration.HTTPClient
		if deps.Configuration.RetainTextContent || client.Protection == nil || !client.RequireProxy || client.Socks5Url == "" {
			return nil, errors.New("private journal restrictions required")
		}
		group := make([]*delivery.Hub, p.Shards)
		for i := range group {
			r := hubRequest{path: filepath.Join(p.Path, fmt.Sprintf("shard-%d.log", i)), engine: "sequential", reply: make(chan hubResult, 1)}
			select {
			case hubs <- r:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			answer := <-r.reply
			if answer.err != nil {
				return nil, answer.err
			}
			group[i] = answer.hub
		}
		return delivery.Sharded(group, p.Name, p.MaxSize, p.MaxAttempts, client.Protection)
	}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	application.RegisterResourceWithRuntime("frontier_next_ready", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		var p struct {
			Path          string               `json:"path"`
			Strategy      next.Strategy        `json:"strategy"`
			MaxPending    int                  `json:"max_pending"`
			HistoryBytes  int                  `json:"history_bytes"`
			StoreEngine   string               `json:"store_engine"`
			SourceRouting bool                 `json:"source_routing"`
			RepeatedPages *repetition.Settings `json:"repeated_pages"`
			Traps         *trap.Settings       `json:"traps"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		client := deps.Configuration.HTTPClient
		if deps.Configuration.RetainTextContent || client.Protection == nil || !client.RequireProxy || client.Socks5Url == "" || len(client.AllowedHostSuffixes) != 1 || client.AllowedHostSuffixes[0] != "onion" {
			return nil, errors.New("direct queue requires captured protection and network restrictions")
		}
		var cores []*next.Core
		var err error
		if spec.ProjectionPath != "" {
			cores, _, err = capture.LoadProjection(ctx, spec.ProjectionPath, spec.ProjectionSHA256, spec, client.Protection.RecoveryPolicy().Digest)
		} else {
			cores, _, err = capture.Load(ctx, spec)
		}
		if err != nil {
			return nil, err
		}
		if p.HistoryBytes == 0 {
			p.HistoryBytes = 64 << 20
		}
		options := next.ReadyQueueOptions{Traps: p.Traps, RepeatedPages: p.RepeatedPages, SynchronousGraph: client.RestrictedPurgeDepth > 0, Key: p.Path, Strategy: p.Strategy, MaxPending: p.MaxPending, HistoryBytes: p.HistoryBytes, ResidentHeads: true, Policy: client.Protection, Extensions: client.ExcludedExtensions, AllowedHostSuffixes: client.AllowedHostSuffixes}
		if policy := deps.Configuration.Fetch; policy != nil {
			options.Backoff = &next.OriginBackoff{Failures: policy.FailureThreshold, Base: policy.HostCooldown.Value(), Maximum: policy.HostCooldownMax.Value()}
		}
		if p.StoreEngine == "resident_spine_fixture" || p.StoreEngine == "resident_spine_accounting_fixture" {
			options.NativeURLAccounting = p.StoreEngine == "resident_spine_accounting_fixture"
			options.NativeSourceRouting = p.SourceRouting
			if options.NativeURLAccounting && options.SynchronousGraph {
				return nil, errors.New("accounting experiment requires asynchronous report projection")
			}
			q, err := next.OpenSpineCaptureQueue(ctx, p.Path+"-spine", options, cores)
			if err != nil {
				return nil, err
			}
			if options.NativeURLAccounting {
				receiver, ok := deps.Reporter.(*report.Store)
				if !ok {
					q.Close()
					return nil, errors.New("native accounting requires a durable report receiver")
				}
				if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
					q.Close()
					return nil, err
				}
			}
			return q, nil
		}
		if p.StoreEngine == "resident_pages_fixture" {
			return next.OpenPagedCaptureQueue(ctx, p.Path+"-pages", options, cores)
		}
		if p.StoreEngine == "sqlite_page_events_fixture" {
			options.ColdEvents = true
			return next.OpenNativeCaptureQueue(ctx, p.Path+"-physical", options, cores)
		}
		if p.StoreEngine == "sqlite_workbench_fixture" {
			return next.OpenNativeCaptureQueue(ctx, p.Path+"-physical", options, cores)
		}
		if p.StoreEngine == "sqlite_workbench" {
			return next.OpenWorkbenchCaptureQueue(ctx, cores, p.Path+"-physical", options)
		}
		if p.StoreEngine == "sqlite" {
			return next.OpenStoredCaptureQueue(ctx, cores, p.Path+"-physical", options)
		}
		if p.StoreEngine != "" && p.StoreEngine != "ram" {
			return nil, errors.New("unsupported experiment store")
		}
		return next.NewReadyQueueRAM(cores, options)
	}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	application.RegisterResourceWithRuntime("frontier_next_requests", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		params := queue.CrawlQueueParams{MaxAttempts: 3}
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		return queue.NewResidentDeliveryCrawlQueue(params)
	}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
	application.RegisterResourceWithRuntime("frontier_next", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		var p struct {
			MaxPending int `json:"max_pending"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		client := deps.Configuration.HTTPClient
		if deps.Configuration.RetainTextContent || client.Protection == nil || !client.RequireProxy || client.Socks5Url == "" || len(client.AllowedHostSuffixes) != 1 || client.AllowedHostSuffixes[0] != "onion" {
			return nil, errors.New("diagnostic requires captured protection, onion restriction, required proxy and disabled text retention")
		}
		load := spec
		load.Progress = func(c capture.Counts) {
			fmt.Fprintf(os.Stderr, "frontiernext capture: scanned=%d active=%d recovered=%d\n", c.Scanned, c.Active, c.CloneRecovered)
		}
		var cores []*next.Core
		var counts capture.Counts
		var err error
		if load.ProjectionPath != "" {
			cores, counts, err = capture.LoadProjection(ctx, load.ProjectionPath, load.ProjectionSHA256, load, client.Protection.RecoveryPolicy().Digest)
		} else {
			cores, counts, err = capture.Load(ctx, load)
		}
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "frontiernext capture complete: scanned=%d active=%d recovered=%d\n", counts.Scanned, counts.Active, counts.CloneRecovered)
		return NewRAMDiagnostic(cores, client.Protection, p.MaxPending, client.ExcludedExtensions)
	}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})

	registerPipelineWorkers(true)
}

func registerPipelineWorkers(private bool) {
	for _, combinedType := range []string{"frontier_next_analysis_sink", "frontier_next_processor"} {
		combinedType := combinedType
		application.RegisterWorkerWithRuntime(combinedType, func(ctx context.Context, raw json.RawMessage, resources map[string]interface{}, deps application.RuntimeDependencies) (worker.Worker, error) {
			var p struct {
				Enabled     []string        `json:"enabled"`
				ObjectStore string          `json:"object_store"`
				Frontier    string          `json:"frontier"`
				Scope       string          `json:"scope"`
				MaxDepth    int             `json:"max_depth"`
				MaxHops     int             `json:"max_hops"`
				Allow       string          `json:"allow_pattern"`
				Deny        string          `json:"deny_pattern"`
				Path        string          `json:"path"`
				History     history.Options `json:"history"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			if private && combinedType != "frontier_next_analysis_sink" {
				supported := map[string]bool{"url": true, "text": true, "title": true, "adversarial": true}
				for _, enabled := range p.Enabled {
					if !supported[enabled] {
						return nil, errors.New("private processor does not declare this extractor's retention support")
					}
				}
			}
			target, ok := resources[p.Frontier].(DiscoveryTarget)
			if !ok {
				return nil, errors.New("native discovery target required")
			}
			if private && !strings.HasPrefix(filepath.Clean(p.Path), "/var/lib/delver-experiments/") {
				return nil, errors.New("private analysis sink path required")
			}
			if p.MaxDepth < 0 || p.MaxHops < 0 {
				return nil, errors.New("negative traversal bound")
			}
			if p.Scope != "same_origin" && p.Scope != "same_domain" && p.Scope != "open_web" {
				return nil, errors.New("invalid scope")
			}
			var allow, deny *regexp.Regexp
			var err error
			if p.Allow != "" {
				allow, err = regexp.Compile(p.Allow)
				if err != nil {
					return nil, err
				}
			}
			if p.Deny != "" {
				deny, err = regexp.Compile(p.Deny)
				if err != nil {
					return nil, err
				}
			}
			sink, err := worker.NewJSONLWorker(worker.JSONLParams{Path: p.Path, History: p.History})
			if err != nil {
				return nil, err
			}
			client := deps.Configuration.HTTPClient
			var extractionWorker worker.Worker
			if combinedType != "frontier_next_analysis_sink" {
				store, ok := resources[p.ObjectStore].(objectstore.ObjectStore)
				if !ok {
					sink.OnComplete()
					return nil, errors.New("processing requires object store")
				}
				extractionWorker = extractor.NewCompositeExtractorWorkerWithConfig(extractor.CompositeArgs{Enabled: p.Enabled, ObjectStore: store}, deps.Configuration)
			}
			processor := &AnalysisSink{Extraction: extractionWorker, Discovery: &Discovery{Service: target, Reporter: deps.Reporter, Scope: p.Scope, MaxDepth: p.MaxDepth, MaxHops: p.MaxHops, AllowedHostSuffixes: client.AllowedHostSuffixes, Allow: allow, Deny: deny}, Sink: sink, Policy: client.Protection}
			completions, hasCompletions := target.(message.AnalysisCompletionStore)
			if supported, ok := target.(interface{ AnalysisCompletionSupported() bool }); ok {
				hasCompletions = hasCompletions && supported.AnalysisCompletionSupported()
			}
			if hasCompletions {
				scope, e := analysisCompletionScope(raw, deps.Configuration)
				if e != nil {
					processor.OnComplete()
					return nil, e
				}
				processor.Completions, processor.CompletionScope = completions, scope
			}
			return processor, nil
		}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})

	}

	application.RegisterWorkerWithRuntime("frontier_next_projection", func(ctx context.Context, raw json.RawMessage, resources map[string]interface{}, deps application.RuntimeDependencies) (worker.Worker, error) {
		var p struct {
			Frontier string `json:"frontier"`
			BulkPoll bool   `json:"bulk_poll"`
		}
		if e := json.Unmarshal(raw, &p); e != nil {
			return nil, e
		}
		q, ok := resources[p.Frontier].(*next.PagedQueue)
		if !ok {
			return nil, errors.New("native paged frontier required")
		}
		receiver, ok := deps.Reporter.(*report.Store)
		if !ok {
			return nil, errors.New("native projection requires the durable report ledger")
		}
		if e := q.BindReportProjectionContext(ctx, receiver); e != nil {
			return nil, e
		}
		return &Projection{Queue: q, BulkPoll: p.BulkPoll, bulkWake: make(chan struct{}, 1)}, nil
	}, application.ContentMetadataOnly, application.ProtectionMetadataOnly)

	for _, kind := range []string{"admission", "publisher", "discovery"} {
		kind := kind
		if !private && kind == "publisher" {
			continue
		}
		application.RegisterWorkerWithRuntime("frontier_next_"+kind, func(ctx context.Context, raw json.RawMessage, resources map[string]interface{}, deps application.RuntimeDependencies) (worker.Worker, error) {
			var p struct {
				Recovery              bool          `json:"recovery"`
				RepairLegacyRedirects bool          `json:"repair_legacy_redirects"`
				Frontier              string        `json:"frontier"`
				Output                string        `json:"output_queue"`
				Strategy              next.Strategy `json:"strategy"`
				Batch                 int           `json:"batch_size"`
				Scope                 string        `json:"scope"`
				MaxDepth              int           `json:"max_depth"`
				MaxHops               int           `json:"max_hops"`
				Allow                 string        `json:"allow_pattern"`
				Deny                  string        `json:"deny_pattern"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			s, ok := resources[p.Frontier].(DiscoveryTarget)
			if !ok {
				return nil, errors.New("frontier_next resource required")
			}
			client := deps.Configuration.HTTPClient
			switch kind {
			case "admission":
				return &Admission{Service: s, Reporter: deps.Reporter, AllowedHostSuffixes: client.AllowedHostSuffixes, Recovery: p.Recovery}, nil
			case "publisher":
				service, ok := s.(*Service)
				if !ok {
					return nil, errors.New("publisher requires the handoff diagnostic resource")
				}
				if p.Batch == 0 {
					p.Batch = 128
				}
				q, ok := resources[p.Output].(queue.Queue)
				if !ok {
					return nil, errors.New("output queue required")
				}
				switch p.Strategy {
				case next.BreadthFirst, next.DepthFirst, next.HostDiverse, next.Adaptive:
				default:
					return nil, errors.New("unsupported traversal")
				}
				if p.Batch < 1 || p.Batch > 128 {
					return nil, errors.New("batch must be 1–128")
				}
				return &Publisher{Service: service, Output: q, Strategy: p.Strategy, Batch: p.Batch, LocalLimit: client.PerOriginConcurrency}, nil
			default:
				var allow, deny *regexp.Regexp
				var err error
				if p.Allow != "" {
					allow, err = regexp.Compile(p.Allow)
					if err != nil {
						return nil, err
					}
				}
				if p.Deny != "" {
					deny, err = regexp.Compile(p.Deny)
					if err != nil {
						return nil, err
					}
				}
				if p.Scope != "same_origin" && p.Scope != "same_domain" && p.Scope != "open_web" {
					return nil, errors.New("unsupported scope")
				}
				if p.MaxDepth < 0 || p.MaxHops < 0 {
					return nil, errors.New("negative traversal bound")
				}
				return &Discovery{Service: s, Reporter: deps.Reporter, Scope: p.Scope, MaxDepth: p.MaxDepth, MaxHops: p.MaxHops, AllowedHostSuffixes: client.AllowedHostSuffixes, Allow: allow, Deny: deny, RepairLegacyRedirects: p.RepairLegacyRedirects}, nil
			}
		}, application.ContentMetadataOnly, application.ProtectionMetadataOnly)
	}
}

// Canonical JSON makes key ordering and formatting irrelevant to the processing
// contract. UseNumber preserves expert configuration integers exactly.
func analysisCompletionScope(parameters json.RawMessage, configuration config.Config) (string, error) {
	bodyFields := append([]string(nil), configuration.ContentBodyFields...)
	sort.Strings(bodyFields)
	version := 1
	if configuration.Traps != nil && configuration.Traps.Enabled && configuration.Traps.Expanded.Enabled {
		version = 2
	}
	raw, err := json.Marshal(struct {
		Version        int
		Parameters     json.RawMessage
		Configuration  config.Config
		BodyFields     []string
		CrawlID, RunID string
	}{version, parameters, configuration, bodyFields, configuration.RuntimeCrawlID, configuration.RuntimeRunID})
	if err != nil {
		return "", err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err = decoder.Decode(&value); err != nil {
		return "", err
	}
	raw, err = json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}
