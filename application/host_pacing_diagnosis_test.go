package application

// A controlled ordering experiment, not a scheduler or limit change.
// Add DIRECT=1 for an admitted-order prefix; add SLOW=1 for mixed 400ms/4s
// response times; add INTERVENTION=1 for the test-only per-host admission cap.
// All three shorthand flags use the DELVER_HOST_PACING_ prefix.
// DELVER_HOST_PACING_DIAG=1 DELVER_HOST_PACING_ROOT=/private/output go test ./application -run '^TestHostPacingDiagnosis$' -count=1 -timeout=8m -v
import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestHostPacingDiagnosis(t *testing.T) {
	if os.Getenv("DELVER_HOST_PACING_DIAG") != "1" {
		t.Skip("set DELVER_HOST_PACING_DIAG=1 for controlled local host-pacing experiment")
	}
	output := os.Getenv("DELVER_HOST_PACING_ROOT")
	require.NotEmpty(t, output)
	require.NoError(t, os.MkdirAll(output, 0700))
	for pair := 0; pair < 5; pair++ {
		order := []string{"clustered", "interleaved"}
		if os.Getenv("DELVER_HOST_PACING_SLOW") == "1" {
			order = []string{"slow_first", "slow_last"}
		}
		if os.Getenv("DELVER_HOST_PACING_INTERVENTION") == "1" {
			order = []string{"uncapped", "host_aware"}
		}
		if pair%2 == 1 {
			order[0], order[1] = order[1], order[0]
		}
		for _, variant := range order {
			t.Run(fmt.Sprintf("pair_%d/%s", pair, variant), func(t *testing.T) {
				storage := os.Getenv("DELVER_HOST_PACING_STORAGE_ROOT")
				if storage == "" {
					storage = "/dev/shm"
				}
				root, err := os.MkdirTemp(storage, "delver-host-pacing-")
				require.NoError(t, err)
				defer os.RemoveAll(root)
				var mu sync.Mutex
				active := map[string]int{}
				peak := map[string]int{}
				hits := map[string]int64{}
				violations := 0
				fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					active[r.Host]++
					if active[r.Host] > peak[r.Host] {
						peak[r.Host] = active[r.Host]
					}
					if active[r.Host] > 2 {
						violations++
					}
					mu.Unlock()
					defer func() { mu.Lock(); active[r.Host]--; mu.Unlock() }()
					delay := 400 * time.Millisecond
					if ((variant == "slow_first" || variant == "uncapped" || variant == "host_aware") && r.Host == "host-0.test") || (variant == "slow_last" && r.Host == "host-7.test") {
						delay = 4 * time.Second
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(delay):
					}
					sum := sha256.Sum256([]byte(r.Host + r.URL.Path))
					w.Header().Set("Content-Type", "text/html")
					fmt.Fprintf(w, "<title>Fixture %x</title><p>%x</p>", sum[:8], sum)
					mu.Lock()
					hits[r.Host]++
					mu.Unlock()
				}))
				defer fixture.Close()
				d := DefaultCrawlDefinition()
				d.Name = "host pacing diagnostic"
				d.Scope = "open_web"
				d.Strategy = "breadth_first"
				d.Seeds = []string{"http://host-0.test/page/0"}
				d.Proxy = ProxySettings{Mode: "http", URL: fixture.URL}
				d.RequestDelay = "100ms"
				d.Concurrency = 16
				d.Termination.WhenDrained = false
				no, zero := false, 0
				d.Network.RespectRobots = &no
				d.Network.MaxRetries = &zero
				d.Fetch.Mode = "fixed"
				d.Fetch.Concurrency = 24
				d.Fetch.Maximum = 24
				d.Fetch.SampleInterval = flow.Duration(100 * time.Millisecond)
				app, err := CompileCrawl(root, "host-pacing", d)
				require.NoError(t, err)
				policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
				require.NoError(t, err)
				defer policy.Close()
				app.Config.HTTPClient.Protection = policy
				shared := util.NewOriginGate()
				shared.SetLimits(2, 100*time.Millisecond)
				app.Config.HTTPClient.GlobalGate = shared
				app.Config.HTTPClient.LocalGate = util.NewOriginGate()
				var params frontier.StoreParams
				for i := range app.Resources {
					if app.Resources[i].Type == "frontier_store" {
						require.NoError(t, json.Unmarshal(app.Resources[i].Parameters, &params))
						params.MaxPending = 10000
						params.MaxPendingPerOrigin = 10000
						app.Resources[i].Parameters, err = json.Marshal(params)
						require.NoError(t, err)
					}
				}
				store, err := frontier.OpenStore(params)
				require.NoError(t, err)
				const hosts = 8
				const pages = 400
				requests := make([]message.FetcherRequest, 0, hosts*pages)
				for i := 0; i < hosts*pages; i++ {
					h, page := i/pages, i%pages
					if variant != "clustered" {
						h, page = i%hosts, i/hosts
					}
					requests = append(requests, message.FetcherRequest{URI: fmt.Sprintf("http://host-%d.test/page/%d", h, page)})
				}
				if os.Getenv("DELVER_HOST_PACING_DIRECT") == "1" {
					for _, request := range requests {
						require.NoError(t, store.Admit(context.Background(), request))
					}
				} else {
					require.NoError(t, store.StageDiscovery(context.Background(), "fixture", requests))
					for {
						n, e := store.DrainDiscovery(context.Background(), 128)
						require.NoError(t, e)
						if n == 0 {
							break
						}
					}
				}
				head, err := store.Candidates(context.Background(), "breadth_first", "", 96)
				require.NoError(t, err)
				prefixHosts := map[string]int{}
				for _, c := range head {
					prefixHosts[c.Request.Host]++
				}
				if os.Getenv("DELVER_HOST_PACING_DIRECT") == "1" {
					if variant == "clustered" {
						require.Len(t, prefixHosts, 1)
					} else {
						require.Len(t, prefixHosts, 8)
					}
				}
				c, err := store.Counts()
				require.NoError(t, err)
				require.EqualValues(t, hosts*pages, c["pending_and_active"])
				require.NoError(t, store.Close())
				ctx, cancel := context.WithCancel(flow.WithBroker(context.Background(), flow.NewBroker(flow.ExecutionLimits{Concurrency: 64, HostConcurrency: 2, HostDelay: flow.Duration(100 * time.Millisecond)})))
				defer cancel()
				var diagnostic *hostPacingDiagnosticStore
				if os.Getenv("DELVER_HOST_PACING_INTERVENTION") == "1" {
					registryMutex.RLock()
					original := resourceFactories["frontier_store"]
					registryMutex.RUnlock()
					RegisterResourceWithRuntime("frontier_store", func(ctx context.Context, raw json.RawMessage, deps RuntimeDependencies) (interface{}, error) {
						resource, e := original(ctx, raw, deps)
						if e != nil {
							return nil, e
						}
						diagnostic = &hostPacingDiagnosticStore{Store: resource.(*frontier.Store), enabled: variant == "host_aware", counts: map[string]int{}, owners: map[string]string{}}
						return diagnostic, nil
					}, ContentMetadataOnly)
					defer RegisterResourceWithRuntime("frontier_store", original, ContentMetadataOnly)
				}
				s, err := NewSupervisor(ctx, app)
				require.NoError(t, err)
				defer s.Close()
				require.NoError(t, s.Execute(ctx, "start", "", ""))
				deadline := time.Now().Add(20 * time.Second)
				for s.control.snapshot().Fetch == nil {
					require.True(t, time.Now().Before(deadline))
					time.Sleep(10 * time.Millisecond)
				}
				warmup, measurement := 3*time.Second, 12*time.Second
				if os.Getenv("DELVER_HOST_PACING_SLOW") == "1" {
					warmup, measurement = 6*time.Second, 18*time.Second
				}
				time.Sleep(warmup)
				before := s.control.snapshot()
				started := time.Now()
				samples := []RuntimeSnapshot{}
				for time.Since(started) < measurement {
					snap := s.control.snapshot()
					require.Empty(t, snap.Health)
					require.EqualValues(t, hosts*pages, snap.Frontier["pending_and_active"]+snap.Frontier["terminal_outcomes"])
					require.LessOrEqual(t, snap.Fetch.Active, 24)
					samples = append(samples, snap)
					time.Sleep(200 * time.Millisecond)
				}
				after := s.control.snapshot()
				seconds := time.Since(started).Seconds()
				success := after.Fetch.Totals.Successes - before.Fetch.Totals.Successes
				mu.Lock()
				counts := map[string]int64{}
				maximum := map[string]int{}
				for k, v := range hits {
					counts[k] = v
				}
				for k, v := range peak {
					maximum[k] = v
				}
				bad := violations
				mu.Unlock()
				require.Zero(t, bad)
				s.control.mu.Lock()
				controller := s.control.prepared.flow
				s.control.mu.Unlock()
				require.NoError(t, s.Close())
				shutdown := controller.Snapshot()
				require.Zero(t, shutdown.Active)
				require.Zero(t, shutdown.ProcessActive)
				result := map[string]interface{}{"host_aware_intervention": variant == "host_aware", "slow_host_experiment": os.Getenv("DELVER_HOST_PACING_SLOW") == "1", "initial_prefix_hosts": prefixHosts, "direct_ordered_admission": os.Getenv("DELVER_HOST_PACING_DIRECT") == "1", "pair": pair, "variant": variant, "seconds": seconds, "successes": success, "successes_s": float64(success) / seconds, "host_completions": counts, "host_peak_active": maximum, "limit_violations": bad, "samples": samples, "final": after, "shutdown": shutdown, "fixture": "Same 3200 URL set and eight origins; ordinary responses 400ms, selected slow host 4s in slow-host experiments; 24 fixed crawl slots, process 64, local host 16, shared host 2/100ms; protection enabled, no Tor"}
				raw, err := json.MarshalIndent(result, "", "  ")
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(output, fmt.Sprintf("pair-%d-%s.json", pair, variant)), raw, 0600))
				t.Logf("%s successes/s=%.3f hosts=%v", variant, float64(success)/seconds, counts)
			})
		}
	}
}

// Test-only counterfactual. It caps queued plus processing work at the existing
// two-per-origin ceiling, leaves other candidates pending, and releases only
// after the existing durable outcome path. It is not a production fix: it has
// no persistence/recovery, redirect, or shared multi-crawl admission machinery.
type hostPacingDiagnosticStore struct {
	*frontier.Store
	mu      sync.Mutex
	enabled bool
	counts  map[string]int
	owners  map[string]string
}

func (s *hostPacingDiagnosticStore) Reserve(ctx context.Context, c frontier.Candidate) (frontier.Candidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled && s.counts[c.Request.Host] >= 2 {
		return c, frontier.ErrCooling
	}
	out, e := s.Store.Reserve(ctx, c)
	if e == nil {
		key := string(out.Request.RequestID)
		if _, ok := s.owners[key]; !ok {
			s.owners[key] = out.Request.Host
			s.counts[out.Request.Host]++
		}
	}
	return out, e
}
func (s *hostPacingDiagnosticStore) finish(r message.FetcherResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := string(r.RequestID)
	if host, ok := s.owners[key]; ok {
		s.counts[host]--
		delete(s.owners, key)
	}
}
func (s *hostPacingDiagnosticStore) Outcome(r message.FetcherResponse) error {
	e := s.Store.Outcome(r)
	if e == nil {
		s.finish(r)
	}
	return e
}
func (s *hostPacingDiagnosticStore) OutcomeAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links []string) error {
	e := s.Store.OutcomeAnalysis(ctx, id, c, links)
	if e == nil {
		s.finish(c.FetcherResponse)
	}
	return e
}
