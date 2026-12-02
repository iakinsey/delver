// Package frontierworker implements frontier orchestration using ordinary workers.
package frontierworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/armon/go-metrics"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/instrument"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"math"
	"net/url"
	"regexp"

	"time"
)

type Params struct {
	Flow                *flow.Controller       `json:"-"`
	RetryShare          float64                `json:"retry_share"`
	AllowedHostSuffixes []string               `json:"allowed_host_suffixes,omitempty"`
	AllowPattern        string                 `json:"allow_pattern"`
	DenyPattern         string                 `json:"deny_pattern"`
	Store               frontier.FrontierStore `json:"-" resource:"frontier_store"`
	Output              queue.Queue            `json:"-" resource:"output_queue"`
	Strategy            string                 `json:"strategy"`
	Scope               string                 `json:"scope"`
	MaxHops             int                    `json:"max_hops"`
	MaxDepth            int                    `json:"max_depth"`
	BatchSize           int                    `json:"batch_size"`
	LowWater            int                    `json:"low_water"`
	Window              int                    `json:"window"`
}
type Worker struct {
	policy   *protection.Policy
	Reporter report.Writer
	metrics  metrics.MetricSink
	Params
	Kind               string
	lastHost           string
	step               uint64
	repeatedStep       uint64
	Selector           frontier.Selector
	allow, deny        *regexp.Regexp
	scanCursor         frontier.ScanCursor
	nextCleanup        time.Time
	Filters            []frontier.Filter
	publisherAdmission bool
	refillWasEmpty     bool
}

func (w *Worker) SetProtection(p *protection.Policy) { w.policy = p }
func (w *Worker) SetReporter(r report.Writer)        { w.Reporter = r }

// Wakeup is optional job-manager wiring, not another scheduling loop. Native
// queues wake the existing publisher after releasing host admission capacity.
func (w *Worker) Wakeup() <-chan struct{} {
	if w.Kind == "publisher" {
		if w.Flow != nil && !w.Flow.HostAdmissionDeferred() {
			return nil
		}
		if source, ok := w.Output.(interface{ PublicationChanges() <-chan struct{} }); ok {
			return source.PublicationChanges()
		}
	}
	return nil
}

// Connected publishers drain durable staging. Standalone accumulators retain
// immediate admission unless application preparation explicitly connects one.
func (w *Worker) SetPublisherAdmission(enabled bool) { w.publisherAdmission = enabled }

func New(p Params, kind string) (*Worker, error) {
	suffixes, err := util.NormalizeHostSuffixes(p.AllowedHostSuffixes)
	if err != nil {
		return nil, err
	}
	p.AllowedHostSuffixes = suffixes

	for _, pattern := range []string{p.AllowPattern, p.DenyPattern} {
		if pattern != "" {
			if _, err := regexp.Compile(pattern); err != nil {
				return nil, err
			}
		}
	}
	if p.Store == nil {
		return nil, fmt.Errorf("frontier_store required")
	}
	if p.Strategy == "" {
		p.Strategy = "host_diverse"
	}
	switch p.Strategy {
	case "breadth_first", "depth_first", "host_diverse", "adaptive":
	default:
		return nil, fmt.Errorf("unsupported strategy %s", p.Strategy)
	}
	if p.Scope == "" {
		p.Scope = "same_domain"
	}
	switch p.Scope {
	case "same_origin", "same_domain", "open_web":
	default:
		return nil, fmt.Errorf("unsupported scope")
	}
	if p.MaxHops == 0 {
		p.MaxHops = 3
	}
	if p.MaxDepth == 0 {
		p.MaxDepth = 10
	}
	if p.BatchSize == 0 {
		p.BatchSize = 32
	}
	if p.LowWater == 0 {
		p.LowWater = 64
	}
	if p.Window == 0 {
		p.Window = 1024
	}
	if p.MaxDepth < 0 || p.MaxHops < 0 || p.BatchSize < 1 || p.LowWater < 1 || p.Window < p.BatchSize {
		return nil, fmt.Errorf("invalid frontier limits")
	}
	if kind == "publisher" && p.Output == nil {
		return nil, fmt.Errorf("output_queue required")
	}
	w := &Worker{Params: p, Kind: kind, metrics: instrument.GetMetrics()}
	if p.AllowPattern != "" {
		w.allow = regexp.MustCompile(p.AllowPattern)
	}
	if p.DenyPattern != "" {
		w.deny = regexp.MustCompile(p.DenyPattern)
	}
	return w, nil
}
func (w *Worker) OnComplete() {}
func (w *Worker) OnMessage(m types.Message) (interface{}, error) {
	return w.OnMessageContext(context.Background(), m)
}
func (w *Worker) OnMessageContext(ctx context.Context, m types.Message) (interface{}, error) {
	if w.Kind == "cleanup" {
		if maintenance, ok := w.Store.(interface {
			Maintain(context.Context, time.Time) error
		}); ok {
			return nil, maintenance.Maintain(ctx, time.Now())
		}
		now := time.Now()
		if now.Before(w.nextCleanup) {
			return nil, nil
		}
		_, err := w.Store.Cleanup(ctx, now)
		if err == nil {
			w.nextCleanup = now.Add(w.Store.CleanupInterval())
		}
		return nil, err
	}
	if w.Kind == "publisher" {
		return nil, w.publish(ctx)
	}
	var c message.CompositeAnalysis
	if err := json.Unmarshal(m.Message, &c); err != nil {
		return nil, err
	}
	var links features.URIs
	if c.Success && c.Has(features.UrlField) {
		if err := c.Load(features.UrlField, &links); err != nil {
			return nil, err
		}
	}
	base := c.EffectiveURI
	if base == "" {
		base = c.URI
	}
	base, err := frontier.Normalize(base, "")
	if err != nil {
		return nil, err
	}
	source, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	if target, ok := w.Store.(interface {
		OutcomeAnalysis(context.Context, string, message.CompositeAnalysis, []string) error
	}); ok {
		if err := target.OutcomeAnalysis(ctx, m.ID, c, links); err != nil {
			return nil, err
		}
	} else if err := w.Store.Outcome(c.FetcherResponse); err != nil {
		return nil, err
	}
	if target, ok := w.Store.(interface {
		FlushRepeated(context.Context, repetition.Writer) error
	}); ok {
		if reporter, ok := w.Reporter.(repetition.Writer); ok {
			if err := target.FlushRepeated(ctx, reporter); err != nil {
				return nil, err
			}
		}
	}
	gatewayBlocked := false
	if target, ok := w.Store.(interface {
		ObserveGateway(context.Context, message.CompositeAnalysis, features.URIs) (bool, error)
	}); ok {
		gatewayBlocked, err = target.ObserveGateway(ctx, c, links)
		if err != nil {
			return nil, err
		}
	}
	var adversarial features.Adversarial
	if c.LoadPermissive(features.AdversarialField, &adversarial) && adversarial.Structure != nil {
		if target, ok := w.Store.(interface {
			ObserveTrap(context.Context, trap.Observation) (bool, error)
		}); ok {
			_, e := target.ObserveTrap(ctx, *adversarial.Structure)
			if e != nil {
				return nil, e
			}
			// The persisted site exclusions filter staging. Independent outward
			// destinations remain eligible after this page supplies decisive evidence.
		}
	}
	var discoveries []message.FetcherRequest
	for _, link := range links {
		if e := w.policy.Check(link); e != nil {
			if errors.Is(e, protection.ErrBlocked) {
				continue
			}
			return nil, e
		}
		uri, err := frontier.Normalize(link, base)
		if err != nil {
			continue
		}
		if !util.URLHostnameAllowed(uri, w.AllowedHostSuffixes) {
			continue
		}
		if w.allow != nil && !w.allow.MatchString(uri) {
			continue
		}
		if w.deny != nil && w.deny.MatchString(uri) {
			continue
		}
		allowed := true
		for _, filter := range w.Filters {
			ok, err := filter.IsAllowed(uri)
			if err != nil {
				return nil, err
			}
			if !ok {
				allowed = false
				break
			}
		}
		if !allowed {
			continue
		}
		target, _ := url.Parse(uri)
		if w.Scope == "same_origin" && (target.Scheme != source.Scheme || target.Host != source.Host) {
			continue
		}
		if w.Scope == "same_domain" && domain(target.Hostname()) != domain(source.Hostname()) {
			continue
		}
		depth, hops := c.Depth+1, c.Hops
		if domain(target.Hostname()) != domain(source.Hostname()) {
			depth = 0
			hops++
		}
		if depth > w.MaxDepth || hops > w.MaxHops {
			continue
		}
		discoveries = append(discoveries, message.FetcherRequest{URI: uri, Origin: c.URI, Depth: depth, Hops: hops, ScopeRoot: c.ScopeRoot})
	}
	if w.Reporter != nil {
		records := []report.URL{}
		for _, r := range discoveries {
			if !util.URLFileExcluded(r.URI, admissionExtensions(w.Store)) {
				records = append(records, report.URL{URI: r.URI, Origin: base})
			}
		}
		var reportErr error
		if writer, ok := w.Reporter.(interface {
			RecordDiscovery(context.Context, string, message.CompositeAnalysis, []report.URL) error
		}); ok {
			reportErr = writer.RecordDiscovery(ctx, m.ID, c, records)
		} else {
			reportErr = w.Reporter.Discover(ctx, records)
		}
		if reportErr != nil {
			return nil, reportErr
		}
	}
	if gatewayBlocked {
		discoveries = nil
	}
	id := fmt.Sprintf("%s:%s:%d:%d:%s", c.RequestID, c.URI, c.Depth, c.Hops, m.ID)
	if err := w.Store.StageDiscovery(ctx, id, discoveries); err != nil {
		return nil, err
	}
	if w.publisherAdmission {
		return nil, nil
	}
	_, err = w.Store.DrainDiscovery(ctx, w.BatchSize)
	return nil, err
}
func domain(h string) string { return util.SiteKey(h) }
func (w *Worker) publishReady(ctx context.Context) error {
	w.refillWasEmpty = false
	if source, ok := w.Store.(interface{ RepeatedDispatchStep() (uint64, error) }); ok {
		step, err := source.RepeatedDispatchStep()
		if err != nil {
			return err
		}
		w.repeatedStep = step
	}

	var n, raw int64
	if target, ok := w.Output.(interface{ PublicationState() (int64, int64, error) }); ok {
		var err error
		n, raw, err = target.PublicationState()
		if err != nil {
			return err
		}
	} else {
		n = w.Output.Len()
		raw = n
	}
	if n < 0 {
		return fmt.Errorf("fetch queue unavailable")
	}
	remaining := w.LowWater - int(n)
	dispatchReason := "dispatch capacity blocked"
	if w.Flow != nil {
		var window int
		remaining, _, window, dispatchReason = w.Flow.DispatchQueueBounds(int(n), int(raw))
		w.Window = window
	}
	if remaining <= 0 {
		if w.Flow != nil {
			w.Flow.ReportDispatch(0, 0, 0, 0, false, dispatchReason)
		}
		return nil
	}
	if w.Flow == nil && remaining > w.BatchSize {
		remaining = w.BatchSize
	}
	selectionStarted := time.Now()
	var candidates []frontier.Candidate
	var err error
	inspected, cooling := 0, 0
	complete := true
	if scanner, ok := w.Store.(interface {
		ScanCandidates(context.Context, string, frontier.ScanCursor, int) (frontier.CandidatePage, error)
	}); ok {
		page, e := scanner.ScanCandidates(ctx, w.Strategy, w.scanCursor, w.Window)
		err = e
		if err == nil {
			if target, ok := w.Store.(interface {
				ParkTraps(context.Context, []frontier.Candidate) error
			}); ok {
				if e := target.ParkTraps(ctx, page.Trapped); e != nil {
					return e
				}
			}
			for _, excluded := range page.Excluded {
				if e := w.Store.Outcome(message.FetcherResponse{FetcherRequest: excluded.Request, FailureClass: "excluded", Error: "file extension excluded by crawl policy"}); e != nil {
					return e
				}
				if w.Flow != nil {
					w.Flow.Record(0, false, false, "excluded", 0, 0, 0)
				}
			}
		}
		candidates = page.Candidates
		w.scanCursor = page.Cursor
		inspected = page.Inspected
		cooling = page.Cooling
		complete = page.Complete
	} else {
		candidates, err = w.Store.Candidates(ctx, w.Strategy, w.lastHost, w.Window)
		inspected = len(candidates)
	}
	if err != nil {
		return err
	}
	hostDeferred := 0
	w.refillWasEmpty = len(candidates) == 0 && complete
	filtered := candidates[:0]
	for _, c := range candidates {
		if e := w.policy.Check(c.Request.URI); e != nil {
			if errors.Is(e, protection.ErrBlocked) {
				continue
			}
			return e
		}
		if target, ok := w.Output.(publicationAdmission); ok {
			ready, e := target.PublicationReady(c.Request)
			if e != nil {
				return e
			}
			if !ready {
				hostDeferred++
				continue
			}
		}
		filtered = append(filtered, c)
	}
	candidates = filtered
	w.publicationTiming("publisher_selection", selectionStarted)
	eligible, published := len(candidates), 0
	reason := "no pending work"
	if hostDeferred > 0 {
		reason = "host admission capacity"
	}
	defer func() {
		if complete || remaining == 0 {
			w.scanCursor = frontier.ScanCursor{}
		}
		if w.Flow != nil {
			w.Flow.ReportDispatch(inspected, cooling, eligible, published, complete, reason)
			w.Flow.ReportHostDeferred(hostDeferred)
		}
	}()
	if !complete {
		reason = "continuing candidate selection"
	} else if cooling > 0 {
		reason = "host cooldown"
	}
	var scores map[string]float64
	if w.Strategy == "adaptive" {
		scores, err = w.Store.Scores(candidates)
		if err != nil {
			return err
		}
	}
	if storage, ok := w.Store.(reservationBatcher); ok && w.Selector == nil {
		if output, ok := w.Output.(publicationBatchQueue); ok {
			result, e := w.publishBatches(ctx, storage, output, candidates, remaining, scores)
			remaining = result.remaining
			published += result.published
			eligible -= result.rejected
			cooling += result.cooling
			hostDeferred += result.hostDeferred
			if result.reason != "" {
				reason = result.reason
			}
			if result.reason == "request budget reached" {
				eligible = 0
			}
			return e
		}
	}
	step, repeatedStep, lastHost := w.step, w.repeatedStep, w.lastHost
	for len(candidates) > 0 && remaining > 0 {
		at, selectErr := w.selectCandidate(candidates, lastHost, step, repeatedStep, scores)
		if selectErr != nil {
			return selectErr
		}

		c := candidates[at]
		candidates = append(candidates[:at], candidates[at+1:]...)
		c, err = w.publishCandidate(ctx, c)
		if errors.Is(err, errOriginCapacity) {
			hostDeferred++
			eligible--
			reason = "host admission capacity"
			var skipped int
			candidates, skipped, err = w.readyPublicationCandidates(ctx, candidates)
			hostDeferred += skipped
			eligible -= skipped
			if err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, queue.ErrGenerationPending) {
			eligible--
			reason = "previous queue generation pending"
			continue
		}
		if errors.Is(err, frontier.ErrTrapExcluded) {
			if target, ok := w.Store.(interface {
				ParkTraps(context.Context, []frontier.Candidate) error
			}); ok {
				if err := target.ParkTraps(ctx, []frontier.Candidate{c}); err != nil {
					return err
				}
			}
			eligible--
			continue
		}
		if errors.Is(err, frontier.ErrDispatchBudget) {
			reason = "request budget reached"
			eligible = 0
			break
		}
		if errors.Is(err, frontier.ErrCooling) {
			cooling++
			eligible--
			reason = "host cooldown"
			continue
		}
		if err != nil {
			return err
		}
		lastHost = util.SiteKey(c.Request.Host)
		if w.Strategy == "adaptive" && step%5 == 4 {
			w.metrics.IncrCounter([]string{"frontier", "exploration"}, 1)
		}
		if c.Discovered > 0 {
			w.metrics.AddSample([]string{"frontier", "scheduling_latency_ms"}, float32(time.Since(time.Unix(0, c.Discovered)).Milliseconds()))
		}
		w.metrics.IncrCounter([]string{"frontier", "published"}, 1)
		step++
		if c.Request.Attempt == 0 {
			repeatedStep++
		}
		w.step, w.repeatedStep, w.lastHost = step, repeatedStep, lastHost
		published++
		reason = "requests published"
		remaining--
	}
	return nil
}

func (w *Worker) SetMetricSink(sink metrics.MetricSink) { w.metrics = sink }

func (w *Worker) SetFlow(controller *flow.Controller, p flow.Policy) {
	w.Flow = controller
	w.RetryShare = p.RetryShare
	w.Window = p.CandidateWindow
	w.BatchSize = p.RefillBatch
}

func retryTurn(step uint64, share float64) bool {
	return math.Floor(float64(step+1)*share) > math.Floor(float64(step)*share)
}

func (w *Worker) selectCandidate(candidates []frontier.Candidate, lastHost string, step, repeatedStep uint64, scores map[string]float64) (int, error) {
	selector := w.Selector
	if selector == nil {
		selector = frontier.Strategy(w.Strategy)
	}
	selection := candidates
	positions := []int{}
	if w.RetryShare > 0 {
		retries := retryTurn(step, w.RetryShare)
		selection, positions = selectCandidateClass(selection, positions, w.Selector != nil, func(c frontier.Candidate) bool {
			return (c.Request.Attempt > 0) == retries
		})
	}
	if policy, ok := w.Store.(interface{ RepeatedAdmissionShare() int }); ok && policy.RepeatedAdmissionShare() > 0 {
		share := policy.RepeatedAdmissionShare()
		chooseRepeated := repetition.Turn(repeatedStep, share)
		freshOnly := true
		for _, entry := range selection {
			if entry.Request.Attempt > 0 || entry.State == "reserved" {
				freshOnly = false
				break
			}
		}
		if freshOnly {
			selection, positions = selectCandidateClass(selection, positions, w.Selector != nil, func(c frontier.Candidate) bool {
				return c.Repeated == chooseRepeated
			})
		}
	}
	at := selector.Select(selection, lastHost, step, scores)
	if at < 0 || at >= len(selection) {
		return -1, fmt.Errorf("selector returned invalid candidate index %d", at)
	}
	if len(positions) > 0 {
		at = positions[at]
	}

	return at, nil
}

func (w *Worker) publish(ctx context.Context) error {
	if err := w.publishReady(ctx); err != nil {
		return err
	}
	retry := w.refillWasEmpty
	start := time.Now()
	err := w.maintainPublication(ctx)
	if w.Flow != nil {
		w.Flow.Measure("publisher_maintenance", time.Since(start))
	}
	if err != nil {
		return err
	}
	if retry {
		return w.publishReady(ctx)
	}
	return nil
}
func (w *Worker) maintainPublication(ctx context.Context) error {
	if target, ok := w.Store.(interface {
		MaintainRepeatedRouting(context.Context, int) error
	}); ok {
		if err := target.MaintainRepeatedRouting(ctx, 128); err != nil {
			return err
		}
	}
	if target, ok := w.Store.(interface {
		FlushRepeated(context.Context, repetition.Writer) error
	}); ok {
		if reporter, ok := w.Reporter.(repetition.Writer); ok {
			if err := target.FlushRepeated(ctx, reporter); err != nil {
				return err
			}
		}
	}

	if target, ok := w.Store.(interface {
		DrainParked(context.Context, int) error
	}); ok {
		if e := target.DrainParked(ctx, w.BatchSize); e != nil {
			return e
		}
	}
	if target, ok := w.Store.(interface {
		DrainRetries(context.Context, int) error
	}); ok {
		if err := target.DrainRetries(ctx, w.Window); err != nil {
			return err
		}
	}
	if target, ok := w.Store.(interface {
		DrainRecrawls(context.Context, int) error
	}); ok {
		if err := target.DrainRecrawls(ctx, w.Window); err != nil {
			return err
		}
	}
	if _, err := w.Store.DrainDiscovery(ctx, w.BatchSize); err != nil {
		return err
	}
	return nil
}
