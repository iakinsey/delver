package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"

	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"

	"strconv"
	"strings"

	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Embed the concrete store so optional production interfaces remain available.
type rpsMeasuredStore struct {
	*frontier.Store
	ctx      context.Context
	caller   string
	times    *diagnosisTimes
	failures *rpsFailureLog
}

type rpsFailureLog struct {
	mu   sync.Mutex
	rows []map[string]interface{}
}

func (f *rpsFailureLog) record(c message.CompositeAnalysis) {
	if f == nil || c.Success {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rows) < 20 {
		f.rows = append(f.rows, map[string]interface{}{"uri": c.URI, "error": c.Error, "failure_class": c.FailureClass, "http_status": c.HTTPCode, "elapsed_ms": c.ElapsedTimeMs, "timestamp": c.Timestamp})
	}
}

func (f *rpsFailureLog) snapshot() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]interface{}{}, f.rows...)
}

func (s *rpsMeasuredStore) OutcomeAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links []string) error {
	s.failures.record(c)
	return s.times.measure(ctx, s.caller+".outcome", func() error { return s.Store.OutcomeAnalysis(ctx, id, c, links) })
}
func (s *rpsMeasuredStore) AccumulateAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs) (blocked bool, err error) {
	s.failures.record(c)
	err = s.times.measure(ctx, s.caller+".analysis", func() error {
		blocked, err = s.Store.AccumulateAnalysis(ctx, id, c, links)
		return err
	})
	return
}
func (s *rpsMeasuredStore) ObserveTrap(ctx context.Context, o trap.Observation) (blocked bool, err error) {
	err = s.times.measure(ctx, s.caller+".trap", func() error { blocked, err = s.Store.ObserveTrap(ctx, o); return err })
	return
}
func (s *rpsMeasuredStore) StageDiscovery(ctx context.Context, id string, requests []message.FetcherRequest) error {
	return s.times.measure(ctx, s.caller+".stage", func() error { return s.Store.StageDiscovery(ctx, id, requests) })
}
func (s *rpsMeasuredStore) MaintainRepeatedRouting(ctx context.Context, n int) error {
	return s.times.measure(ctx, s.caller+".routing", func() error { return s.Store.MaintainRepeatedRouting(ctx, n) })
}
func (s *rpsMeasuredStore) FlushRepeated(ctx context.Context, w repetition.Writer) error {
	return s.times.measure(ctx, s.caller+".projection", func() error { return s.Store.FlushRepeated(ctx, w) })
}
func (s *rpsMeasuredStore) DrainParked(ctx context.Context, n int) error {
	return s.times.measure(ctx, s.caller+".parked", func() error { return s.Store.DrainParked(ctx, n) })
}
func (s *rpsMeasuredStore) DrainRetries(ctx context.Context, n int) error {
	return s.times.measure(ctx, s.caller+".retry", func() error { return s.Store.DrainRetries(ctx, n) })
}
func (s *rpsMeasuredStore) DrainRecrawls(ctx context.Context, n int) error {
	return s.times.measure(ctx, s.caller+".recrawl", func() error { return s.Store.DrainRecrawls(ctx, n) })
}
func (s *rpsMeasuredStore) DrainDiscovery(ctx context.Context, n int) (count int, err error) {
	err = s.times.measure(ctx, s.caller+".drain", func() error {
		if os.Getenv("DELVER_RPS_INTERVENTION") == "publisher_only" && s.caller == "discover" {
			return nil
		}
		count, err = s.Store.DrainDiscovery(ctx, n)
		return err
	})
	return
}
func (s *rpsMeasuredStore) ScanCandidates(ctx context.Context, strategy string, c frontier.ScanCursor, n int) (page frontier.CandidatePage, err error) {
	err = s.times.measure(ctx, s.caller+".selection", func() error { page, err = s.Store.ScanCandidates(ctx, strategy, c, n); return err })
	return
}
func (s *rpsMeasuredStore) Reserve(ctx context.Context, c frontier.Candidate) (out frontier.Candidate, err error) {
	err = s.times.measure(ctx, s.caller+".reserve", func() error { out, err = s.Store.Reserve(ctx, c); return err })
	return
}
func (s *rpsMeasuredStore) Published(c frontier.Candidate) error {
	return s.times.measure(s.ctx, s.caller+".published", func() error { return s.Store.Published(c) })
}
func (w *diagnosisWorker) SetProtection(p *protection.Policy) {
	if target, ok := w.Worker.(interface{ SetProtection(*protection.Policy) }); ok {
		target.SetProtection(p)
	}
}
func (w *diagnosisWorker) SetPublisherAdmission(enabled bool) {
	if target, ok := w.Worker.(interface{ SetPublisherAdmission(bool) }); ok {
		target.SetPublisherAdmission(enabled)
	}
}
func (w *diagnosisWorker) SetReporter(r report.Writer) {
	if target, ok := w.Worker.(interface{ SetReporter(report.Writer) }); ok {
		target.SetReporter(r)
	}
}

type rpsMeasurement struct{ Successes, Unique, CPUPerSuccess, AllocPerSuccess, CleanupPerSecond, GCPer1000Success float64 }

func rpsCPU() float64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		panic(err)
	}
	return float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6
}

func rpsWorkDir(t testing.TB) string {
	t.Helper()
	root := os.Getenv("DELVER_DIAG_ROOT")
	if root == "" {
		t.Fatal("DELVER_DIAG_ROOT required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	path, err := os.MkdirTemp(root, "work-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() && os.Getenv("DELVER_DIAG_KEEP_FAILURE") == "1" {
			t.Logf("Preserved synthetic failure fixture: %s", path)
			return
		}
		os.RemoveAll(path)
	})
	return path
}
func rpsWrite(t testing.TB, name string, value interface{}) {
	t.Helper()
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(os.Getenv("DELVER_DIAG_ROOT"), fmt.Sprintf("%s-%d.json", name, os.Getpid())), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func rpsWriteMeasured(t testing.TB, name string, cpu float64, allocated uint64, value map[string]interface{}) {
	value["cpu_seconds_measured"] = cpu
	value["allocated_bytes_measured"] = allocated
	options := map[string]string{}
	for _, key := range []string{"DELVER_DIAG_LINKS", "DELVER_DIAG_KNOWN_LINKS", "DELVER_DIAG_KNOWN_ORIGINS", "DELVER_DIAG_FINITE_PAGES", "DELVER_DIAG_FETCH_PHASE_ONLY"} {
		options[key] = os.Getenv(key)
	}
	value["fixture_options"] = options
	rpsWrite(t, name, value)
}
func TestRPSSustainedPipeline(t *testing.T) {
	for _, variant := range []string{"small", "backlog", "cleanup", "host_prefix"} {
		t.Run(variant, func(t *testing.T) { runRPSSustained(t, variant) })
	}
}
func BenchmarkRPSSustainedPipeline(b *testing.B) {
	for _, variant := range []string{"small", "backlog", "cleanup", "host_prefix"} {
		b.Run(variant, func(b *testing.B) {
			var sum rpsMeasurement
			for i := 0; i < b.N; i++ {
				m := runRPSSustained(b, variant)
				sum.Successes += m.Successes
				sum.Unique += m.Unique
				sum.CPUPerSuccess += m.CPUPerSuccess
				sum.AllocPerSuccess += m.AllocPerSuccess
				sum.CleanupPerSecond += m.CleanupPerSecond
				sum.GCPer1000Success += m.GCPer1000Success
			}
			b.ReportMetric(sum.Successes/float64(b.N), "successes/s")
			b.ReportMetric(sum.Unique/float64(b.N), "unique-html/s")
			b.ReportMetric(sum.CPUPerSuccess/float64(b.N), "cpu-s/success")
			b.ReportMetric(sum.AllocPerSuccess/float64(b.N), "allocated-B/success")
			b.ReportMetric(sum.CleanupPerSecond/float64(b.N), "cleanup-records/s")
			b.ReportMetric(sum.GCPer1000Success/float64(b.N), "gc/1000-successes")
		})
	}
}
func runRPSSustained(t testing.TB, variant string) rpsMeasurement {
	if os.Getenv("DELVER_RPS_DIAG") != "1" {
		t.Skip("opt-in diagnostic: set DELVER_RPS_DIAG=1 and DELVER_DIAG_ROOT")
	}
	seconds := 90 * time.Second
	if v := os.Getenv("DELVER_DIAG_DURATION"); v != "" {
		var err error
		seconds, err = time.ParseDuration(v)
		if err != nil || seconds < 45*time.Second {
			t.Fatal("invalid DELVER_DIAG_DURATION")
		}
	}

	warmup := 30 * time.Second
	if value := os.Getenv("DELVER_DIAG_WARMUP"); value != "" {
		var err error
		warmup, err = time.ParseDuration(value)
		if err != nil || warmup < 30*time.Second || seconds < warmup+15*time.Second {
			t.Fatal("invalid DELVER_DIAG_WARMUP or insufficient measurement duration")
		}
	}

	capacity, staged := 10000, 600000
	if variant == "small" {
		capacity, staged = 256, 0
	}
	if variant == "host_prefix" {
		capacity = 100000
	}
	finitePages := 0
	fetchPhaseOnly := os.Getenv("DELVER_DIAG_FETCH_PHASE_ONLY") == "1"
	if value := os.Getenv("DELVER_DIAG_FINITE_PAGES"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 128 || n > 100000 {
			t.Fatal("DELVER_DIAG_FINITE_PAGES must be between 128 and 100000")
		}
		if variant != "small" {
			t.Fatal("finite diagnostic requires the small variant")
		}
		finitePages, capacity = n, n
	}
	if fetchPhaseOnly && finitePages == 0 {
		t.Fatal("fetch-phase measurement requires a finite corpus; it is not a staged-drain gate")
	}
	links := 16
	if value := os.Getenv("DELVER_DIAG_LINKS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 8192 {
			t.Fatal("DELVER_DIAG_LINKS must be between 1 and 8192")
		}
		links = n
	}
	// A stable destination pool reproduces directories which repeatedly publish
	// already-known URLs. The ordinary fixture retains its unique-link workload.
	knownLinks := 0
	if value := os.Getenv("DELVER_DIAG_KNOWN_LINKS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > links {
			t.Fatal("DELVER_DIAG_KNOWN_LINKS must be between zero and DELVER_DIAG_LINKS")
		}
		knownLinks = n
	}
	knownOrigins := 0
	if value := os.Getenv("DELVER_DIAG_KNOWN_ORIGINS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > max(1, knownLinks) {
			t.Fatal("DELVER_DIAG_KNOWN_ORIGINS must be between 1 and the known-link count")
		}
		knownOrigins = n
	}
	knownURI := func(n int) string {
		if knownOrigins > 0 {
			return fmt.Sprintf("http://known-%d.test/page/%d", n%knownOrigins, n)
		}
		return fmt.Sprintf("http://known-%d.test/page", n)
	}
	times := &diagnosisTimes{values: map[string][]float64{}}
	failures := &rpsFailureLog{}

	var hits int64
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		delay := 25 * time.Millisecond
		if variant == "host_prefix" {
			delay = 250 * time.Millisecond
			if strings.HasPrefix(r.Host, "busy-") {
				delay = time.Second
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
		if strings.Contains(r.Host, "blocked.invalid") {
			t.Error("blocked destination fetched")
		}

		w.Header().Set("Content-Type", "text/html")
		identity := sha256.Sum256([]byte(r.URL.String()))
		fmt.Fprintf(w, "<title>Fixture %x</title><p>%s</p>", identity[:8], strings.Repeat(fmt.Sprintf("%x ", identity), 96))
		for j := 0; j < links; j++ {
			if j < knownLinks {
				fmt.Fprintf(w, `<a href="%s">child</a>`, knownURI(j))
				continue
			}
			if finitePages > 0 {
				index := 0
				_, _ = fmt.Sscanf(r.Host, "initial-%d.test", &index)
				fmt.Fprintf(w, `<a href="http://initial-%d.test/page">child</a>`, (index*17+j+1)%finitePages)
				continue
			}
			target := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", r.URL.String(), j)))
			if variant == "host_prefix" && j < 12 {
				fmt.Fprintf(w, `<a href="http://busy-%d.test/%x">child</a>`, j%2, target[:12])
			} else {
				fmt.Fprintf(w, `<a href="http://next-%x.test/page">child</a>`, target[:12])
			}
		}

	}))
	defer site.Close()
	root := rpsWorkDir(t)
	d := DefaultCrawlDefinition()
	d.Name = "frontier diagnostic"
	d.Scope = "open_web"
	d.Strategy = "breadth_first"
	d.RequestDelay = "0s"
	d.Termination.WhenDrained = false
	d.Proxy = ProxySettings{Mode: "http", URL: site.URL}
	no := false
	d.Network.RespectRobots = &no
	zero := 0
	d.Network.MaxRetries = &zero
	d.Fetch.Mode = "fixed"
	d.Fetch.Concurrency = 32
	d.Fetch.Maximum = 32
	d.Fetch.SampleInterval = flow.Duration(100 * time.Millisecond)
	if v := os.Getenv("DELVER_DIAG_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			t.Fatal("invalid DELVER_DIAG_CONCURRENCY")
		}
		d.Fetch.Concurrency = n
		d.Fetch.Maximum = n
	}
	if v := os.Getenv("DELVER_DIAG_SAMPLE"); v != "" {
		n, err := time.ParseDuration(v)
		if err != nil || n <= 0 {
			t.Fatal("invalid DELVER_DIAG_SAMPLE")
		}
		d.Fetch.SampleInterval = flow.Duration(n)
	}
	d.Fetch.DownstreamHigh = 128
	d.Fetch.DownstreamLow = 64
	d.Seeds = []string{"http://seed.test/extra"}
	app, err := CompileCrawl(root, "diagnosis", d)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	app.Config.HTTPClient.Protection = policy
	var fixtureParams frontier.StoreParams
	for _, resource := range app.Resources {
		if resource.Type == "frontier_store" {
			if err := json.Unmarshal(resource.Parameters, &fixtureParams); err != nil {
				t.Fatal(err)
			}
		}
	}
	fixtureParams.MaxPending, fixtureParams.MaxPendingPerOrigin = capacity, capacity
	fixture, err := frontier.OpenStore(fixtureParams)
	if err != nil {
		t.Fatal(err)
	}
	preload := func(ctx context.Context) error {
		if finitePages > 0 {
			// Seed only compact analysis metadata for the common provenance.
			// Ordinary independent content stays unconfirmed and is not excluded.
			signature := make([]uint64, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://prior.test/page"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{
				features.TextField:        "Harmless synthetic directory source for a reproducible local workload",
				features.AdversarialField: features.Adversarial{Structure: &trap.Observation{Signature: signature, Tokens: 80}},
			}}
			if err := fixture.AnalyzeRepeated(ctx, "initial-provenance", c, []string{"http://fixture-destination.test/"}, 0); err != nil {
				return err
			}
		}
		for i := 0; i < knownLinks; i++ {
			request := message.FetcherRequest{URI: knownURI(i)}
			if err := fixture.Admit(ctx, request); err != nil {
				return err
			}
			rows, _, err := fixture.Pending(ctx, "", 1)
			if err != nil || len(rows) != 1 {
				return fmt.Errorf("known fixture request unavailable: %v", err)
			}
			request = rows[0].Request
			if err := fixture.Outcome(message.FetcherResponse{FetcherRequest: request, Success: true}); err != nil {
				return err
			}
		}
		initial := make([]message.FetcherRequest, capacity)
		for i := range initial {
			initial[i] = message.FetcherRequest{URI: fmt.Sprintf("http://initial-%d.test/page", i)}
			if finitePages > 0 {
				initial[i].Origin = "http://prior.test/page"
			}
			if variant == "host_prefix" && i < capacity*95/100 {
				initial[i].URI = fmt.Sprintf("http://busy-%d.test/initial-%d", i%2, i)
			}
		}
		if err := fixture.StageDiscovery(ctx, "initial", initial); err != nil {
			return err
		}
		for remaining := capacity; remaining > 0; {
			n, err := fixture.DrainDiscovery(ctx, 128)
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("fixture admission made no progress")
			}
			remaining -= n
		}

		requests := make([]message.FetcherRequest, staged)
		for i := range requests {
			requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://staged-%d.test/page", i)}
		}
		if err := fixture.StageDiscovery(ctx, "preloaded", requests); err != nil {
			return err
		}
		return nil
	}
	if err := preload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DELVER_RPS_ORIGIN_FRONTIER") == "1" {
		fixture.SetProtection(policy)
		for {
			state, err := fixture.PrepareOriginCatalog(context.Background(), 128)
			if err != nil {
				t.Fatal(err)
			}
			if state.Phase == "ready" {
				break
			}
		}
		for {
			state, err := fixture.VerifyOriginCatalog(context.Background(), 128)
			if err != nil {
				t.Fatal(err)
			}
			if state.Verified {
				break
			}
		}
		if err := fixture.ActivateOriginCatalog(context.Background(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		for {
			state, err := fixture.CompactOriginCatalog(context.Background(), 128)
			if err != nil {
				t.Fatal(err)
			}
			if state.Compacted {
				break
			}
		}
	}
	fixtureCounts, err := fixture.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if fixtureCounts["deferred_discoveries"] != int64(staged) {
		t.Fatal("staged fixture count differs", fixtureCounts)
	}
	shortest, _ := json.Marshal(message.FetcherRequest{URI: "http://staged-0.test/page"})
	minimumStagedBytes := int64(staged) * (80 + int64(len(shortest)))
	cacheBytes := int64(64 << 20)
	if staged > 0 && minimumStagedBytes <= cacheBytes {
		t.Fatal("staged fixture does not exceed configured cache")
	}

	if err := fixture.Close(); err != nil {
		t.Fatal(err)
	}

	var actual *frontier.Store
	registryMutex.RLock()
	originalResource := resourceFactories["frontier_store"]
	originalWorkers := map[string]RuntimeWorkerFactory{}
	for _, kind := range []string{"frontier_admission", "frontier_accumulator", "frontier_publisher"} {
		originalWorkers[kind] = workerFactories[kind]
	}
	registryMutex.RUnlock()
	RegisterResourceWithRuntime("frontier_store", func(ctx context.Context, raw json.RawMessage, deps RuntimeDependencies) (interface{}, error) {
		var p frontier.StoreParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		p.MaxPending = capacity
		p.MaxPendingPerOrigin = capacity
		data, _ := json.Marshal(p)
		resource, err := originalResource(ctx, data, deps)
		if err != nil {
			return nil, err
		}
		actual = resource.(*frontier.Store)
		return actual, nil
	}, ContentMetadataOnly)
	for kind, original := range originalWorkers {
		kind, original := kind, original
		RegisterWorkerWithRuntime(kind, func(ctx context.Context, raw json.RawMessage, resources map[string]interface{}, deps RuntimeDependencies) (worker.Worker, error) {
			caller := map[string]string{"frontier_admission": "admit", "frontier_accumulator": "discover", "frontier_publisher": "publish"}[kind]
			copied := map[string]interface{}{}
			for k, v := range resources {
				copied[k] = v
			}
			wrapped := &rpsMeasuredStore{Store: actual, ctx: ctx, caller: caller, times: times, failures: failures}
			copied["frontier"] = wrapped
			if caller == "publish" {
				copied["requests"] = &diagnosisQueue{Queue: resources["requests"].(queue.Queue), times: times}
			}
			w, err := original(ctx, raw, copied, deps)
			if err != nil {
				return nil, err
			}
			return &diagnosisWorker{Worker: w, times: times, caller: caller}, nil
		}, ContentMetadataOnly)
	}
	defer func() {
		RegisterResourceWithRuntime("frontier_store", originalResource, ContentMetadataOnly)
		for kind, original := range originalWorkers {
			RegisterWorkerWithRuntime(kind, original, ContentMetadataOnly)
		}
	}()
	// Keep execution limits independent of the benchmark's CPU affinity.
	limits := flow.ExecutionLimits{Concurrency: 128, HostConcurrency: 2, HostDelay: flow.Duration(100 * time.Millisecond)}
	ctx, cancel := context.WithCancel(flow.WithBroker(context.Background(), flow.NewBroker(limits)))
	defer cancel()
	s, err := NewSupervisor(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Execute(ctx, "start", "", ""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		s.control.mu.Lock()
		ready := s.control.prepared != nil
		s.control.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runtime not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	started := time.Now()
	beforeIO, _ := os.ReadFile("/proc/self/io")
	cleanupCtx, stopCleanup := context.WithCancel(ctx)
	var cleanupScanned int64
	cleanupCtx = protection.WithCleanupReporter(cleanupCtx, func(n int64) { atomic.AddInt64(&cleanupScanned, n) })
	cleanupDone := make(chan struct{})
	cleanupErrors := make(chan error, 1)
	defer stopCleanup()
	go func() {
		defer close(cleanupDone)
		if variant != "cleanup" {
			return
		}
		for cleanupCtx.Err() == nil {
			e := times.measure(cleanupCtx, "cleanup.purge", func() error {
				return actual.PurgeMatching(cleanupCtx, func(uri string) bool { return strings.Contains(uri, "blocked.invalid") })
			})
			if e != nil && cleanupCtx.Err() == nil {
				cleanupErrors <- e
				return
			}
			select {
			case <-cleanupCtx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	var samples []map[string]interface{}
	var warmCPU float64
	var warmAlloc uint64
	var warmCaptured bool
	var warmGC uint32
	var warmCleanup int64
	finiteCompleted := false
	for time.Since(started) < seconds {
		snap := s.control.snapshot()
		if !warmCaptured && time.Since(started) >= warmup {
			warmCaptured = true
			warmCPU = rpsCPU()
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			warmAlloc = mem.TotalAlloc
			warmGC = mem.NumGC
			warmCleanup = atomic.LoadInt64(&cleanupScanned)
		}
		samples = append(samples, map[string]interface{}{"seconds": time.Since(started).Seconds(), "snapshot": snap, "http_hits": atomic.LoadInt64(&hits)})
		if finitePages > 0 && snap.Fetch != nil && snap.Fetch.Totals.Successes >= int64(finitePages+1) && snap.Frontier["pending_and_active"] == 0 && (fetchPhaseOnly || snap.Frontier["deferred_discoveries"] == 0) {
			settled := snap.Fetch.Active == 0 && snap.Fetch.NetworkActive == 0
			for _, name := range []string{"requests", "fetched", "analyzed", "results", "seeds"} {
				settled = settled && snap.Queues[name] == 0
			}
			for _, name := range []string{"fetch", "extract", "discover", "save", "admit_seeds", "starting_urls"} {
				settled = settled && snap.Workers[name].Active == 0
			}
			if settled {
				finiteCompleted = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	final := s.control.snapshot()
	elapsed := time.Since(started)
	measuredCPU := rpsCPU() - warmCPU
	var measuredMem runtime.MemStats
	runtime.ReadMemStats(&measuredMem)
	measuredAlloc := measuredMem.TotalAlloc - warmAlloc
	gateSeen := false
	for _, sample := range samples {
		snapshot := sample["snapshot"].(RuntimeSnapshot)
		if snapshot.Fetch != nil && snapshot.Fetch.Reason == "downstream_high" && snapshot.Fetch.NetworkActive == 0 {
			gateSeen = true
		}
	}
	stopCleanup()
	<-cleanupDone
	select {
	case e := <-cleanupErrors:
		t.Fatal(e)
	default:
	}
	profileView, profileErr := actual.RepeatedPages(ctx, "", "", 1)
	if profileErr != nil {
		t.Fatal(profileErr)
	}
	completedAnalyses := final.Frontier["terminal_outcomes"] - int64(knownLinks)
	rpsWrite(t, variant+"-profile-coverage", map[string]interface{}{"coverage": profileView.Coverage, "completed_analyses": completedAnalyses, "fetch_successes": final.Fetch.Totals.Successes, "note": "Inspection after measurement, before shutdown; queued fetches are not analyzed yet; no page bodies retained"})
	if knownOrigins > 0 && profileView.Coverage["eligible"] < completedAnalyses*95/100 {
		t.Fatal("bounded-destination fixture did not exercise repeated-page analysis", profileView.Coverage)
	}
	s.control.mu.Lock()
	controller := s.control.prepared.flow
	s.control.mu.Unlock()
	closeStart := time.Now()
	err = s.Close()
	closeDuration := time.Since(closeStart)
	shutdown := controller.Snapshot()
	if shutdown.Active != 0 || shutdown.NetworkActive != 0 || shutdown.ProcessActive != 0 {
		t.Fatalf("shutdown leaked execution capacity: active=%d network=%d process=%d", shutdown.Active, shutdown.NetworkActive, shutdown.ProcessActive)
	}
	afterIO, _ := os.ReadFile("/proc/self/io")
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	runtime.GC()
	var liveMem runtime.MemStats
	runtime.ReadMemStats(&liveMem)
	rpsWriteMeasured(t, variant, measuredCPU, measuredAlloc, map[string]interface{}{"fixture_failures": failures.snapshot(), "network_timeouts": map[string]string{"request": app.Config.HTTPClient.Timeout.String(), "connect": app.Config.HTTPClient.ConnectTimeout.String(), "headers": app.Config.HTTPClient.HeaderTimeout.String(), "body": app.Config.HTTPClient.BodyTimeout.String()}, "origin_frontier": os.Getenv("DELVER_RPS_ORIGIN_FRONTIER") == "1", "variant": variant, "pid": os.Getpid(), "gomaxprocs": runtime.GOMAXPROCS(0), "protection_rules_version": policy.Snapshot().RulesVersion, "retain_text_content": app.Config.RetainTextContent, "cleanup_records_scanned": atomic.LoadInt64(&cleanupScanned), "cleanup_records_measured": atomic.LoadInt64(&cleanupScanned) - warmCleanup, "gc_cycles_measured": measuredMem.NumGC - warmGC, "storage_root": root, "elapsed_seconds": elapsed.Seconds(), "warmup_seconds": warmup.Seconds(), "runtime_started_unix_seconds": float64(started.UnixNano()) / 1e9, "capacity": capacity, "initial_staged": staged, "minimum_staged_key_value_bytes": minimumStagedBytes, "cache_budget_bytes": cacheBytes, "links_per_page": links, "samples": samples, "final": final, "phase_times": times.snapshot(), "http_hits": atomic.LoadInt64(&hits), "close_seconds": closeDuration.Seconds(), "shutdown": shutdown, "io_before": string(beforeIO), "io_after": string(afterIO), "heap_bytes": mem.HeapAlloc, "shutdown_live_heap_bytes": liveMem.HeapAlloc, "shutdown_heap_sys_bytes": liveMem.HeapSys, "shutdown_heap_idle_bytes": liveMem.HeapIdle, "shutdown_heap_released_bytes": liveMem.HeapReleased, "goroutines": runtime.NumGoroutine(), "intervention": os.Getenv("DELVER_RPS_INTERVENTION"), "measurement_note": "Phase times are inclusive and overlap across workers. Setup excluded; shutdown timing reported separately. Experiments alter only the test wrapper."})
	if err != nil {
		t.Fatal(err)
	}
	if finitePages > 0 && !finiteCompleted {
		t.Fatal("finite fixture did not settle; all URL and discovery ownership must drain")
	}
	if finitePages > 0 && final.Fetch.Totals.Successes != int64(finitePages+1) {
		t.Fatal("finite fixture did not fetch each expected URL exactly once", final.Fetch.Totals.Successes, finitePages+1)
	}
	// Validate after measurement so failure checks cannot perturb its timing.
	for _, sample := range samples {
		snapshot := sample["snapshot"].(RuntimeSnapshot)
		if len(snapshot.Health) != 0 || snapshot.Fetch == nil {
			t.Fatalf("unhealthy benchmark runtime: %+v", snapshot.Health)
		}
		if snapshot.Fetch.Totals.Failures != 0 {
			t.Fatalf("unexpected fixture fetch failures: %d", snapshot.Fetch.Totals.Failures)
		}
		for name, activity := range snapshot.Workers {
			if activity.Errors != 0 {
				t.Fatalf("fixture worker %s reported %d errors", name, activity.Errors)
			}
		}
	}
	if os.Getenv("DELVER_DIAG_REQUIRE_GATE") == "1" && !gateSeen {
		t.Fatal("did not reproduce idle network with downstream gate")
	}
	warm := warmup.Seconds()
	var first *RuntimeSnapshot
	var firstAt float64
	for _, sample := range samples {
		at := sample["seconds"].(float64)
		if at >= warm {
			snap := sample["snapshot"].(RuntimeSnapshot)
			first = &snap
			firstAt = at
			break
		}
	}
	if first == nil || first.Fetch == nil || final.Fetch == nil {
		t.Fatal("no warm measurement")
	}
	duration := elapsed.Seconds() - firstAt
	successes := float64(final.Fetch.Totals.Successes - first.Fetch.Totals.Successes)
	if successes <= 0 {
		t.Fatal("no sustained successful work")
	}
	return rpsMeasurement{GCPer1000Success: 1000 * float64(measuredMem.NumGC-warmGC) / successes, CleanupPerSecond: float64(atomic.LoadInt64(&cleanupScanned)-warmCleanup) / duration, CPUPerSuccess: measuredCPU / successes, AllocPerSuccess: float64(measuredAlloc) / successes, Successes: float64(final.Fetch.Totals.Successes-first.Fetch.Totals.Successes) / duration, Unique: float64(final.Frontier["unique_html"]-first.Frontier["unique_html"]) / duration}

}
