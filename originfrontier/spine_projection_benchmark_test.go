package originfrontier_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// Actual protected scheduling metadata, one shared durable report receiver, and
// concurrent native completions. This measures integrated report maintenance,
// not HTTP throughput or final live fetch-bound acceptance.
func BenchmarkSpineCapturedProjection(b *testing.B)      { benchmarkSpineCapturedProjection(b, false) }
func BenchmarkSpineCapturedProjectionCycle(b *testing.B) { benchmarkSpineCapturedProjection(b, true) }
func benchmarkSpineCapturedProjection(b *testing.B, cycle bool) {
	if b.N != 1 {
		b.Fatal("use -benchtime=1x")
	}
	ctx := context.Background()
	for _, key := range []string{"DELVER_FRONTIERLAB_POLICY_DB", "DELVER_SPINE_POLICY_DIGEST", "DELVER_SPINE_CAPTURE", "DELVER_SPINE_CAPTURE_SHA256", "DELVER_SPINE_OWNERS_SHA256", "DELVER_SPINE_RECORDS_SHA256"} {
		if os.Getenv(key) == "" {
			b.Fatalf("missing isolated fixture %s", key)
		}
	}
	policy, e := protection.Open(os.Getenv("DELVER_FRONTIERLAB_POLICY_DB"))
	if e != nil {
		b.Fatal(e)
	}
	defer policy.Close()
	digest := os.Getenv("DELVER_SPINE_POLICY_DIGEST")
	if policy.RecoveryPolicy().Digest != digest {
		b.Fatal("protection revision mismatch")
	}
	cores, source, e := capture.LoadProjection(ctx, os.Getenv("DELVER_SPINE_CAPTURE"), os.Getenv("DELVER_SPINE_CAPTURE_SHA256"), capture.Spec{Shards: 4, OwnersSHA256: os.Getenv("DELVER_SPINE_OWNERS_SHA256"), RecordsSHA256: os.Getenv("DELVER_SPINE_RECORDS_SHA256")}, digest)
	if e != nil {
		b.Fatal(e)
	}
	root := b.TempDir()
	layout, e := next.NewLayout(root, 4)
	if e != nil {
		b.Fatal(e)
	}
	receiver, e := report.Open(filepath.Join(root, "receiver.sqlite"), false)
	if e != nil {
		b.Fatal(e)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	type owner struct {
		s     *next.SpineStore
		work  []next.Work
		pages []next.SpinePage
	}
	families, familyFixtureHash := capturedProjectionFamilies(b, policy)
	familySeparate := os.Getenv("DELVER_SPINE_FAMILIES_SEPARATE") == "true"
	if familySeparate && !cycle {
		b.Fatal("separate family comparison requires the complete-cycle benchmark")
	}
	owners := make([]owner, 4)
	for i := range owners {
		o := &owners[i]
		rows := cores[i].Snapshot()
		if len(rows) < 512 {
			b.Fatal("insufficient actual pending cohort")
		}
		o.work = append([]next.Work(nil), rows[:512]...)
		o.s, e = next.OpenSpineStore(filepath.Join(root, fmt.Sprintf("owner-%d", i)), layout.Shards[i].Token, layout.Buckets(i), 16, policy)
		if e != nil {
			b.Fatal(e)
		}
		defer o.s.Close()
		for j := 0; j < 512; j += 128 {
			pages, e := o.s.Append(ctx, fmt.Sprintf("cohort-%d", j), o.work[j:j+128])
			if e != nil {
				b.Fatal(e)
			}
			o.pages = append(o.pages, pages...)
		}
	}
	cores = nil
	cycles := 128
	if value := os.Getenv("DELVER_SPINE_PROJECTION_CYCLES"); value != "" {
		var err error
		cycles, err = strconv.Atoi(value)
		if err != nil || cycles < 128 || cycles > 512 {
			b.Fatal("projection cycles must be 128..512")
		}
	}
	var maintenance, selection [4][]float64
	stageSamples := map[string][]float64{}
	readStages := func() map[string]int64 {
		out := map[string]int64{}
		for _, o := range owners {
			m := o.s.WriteMetrics()
			for _, key := range []string{"projection_cursor_ns", "projection_read_ns", "projection_write_ns", "projection_retire_ns"} {
				out[key] += m[key]
			}
		}
		return out
	}
	failures := make(chan error, 24)
	var wg sync.WaitGroup
	start := make(chan struct{})
	b.ResetTimer()
	started := time.Now()
	for i := range owners {
		o := &owners[i]
		for producer := 0; producer < 4; producer++ {
			wg.Add(1)
			go func(producer int) {
				defer wg.Done()
				<-start
				for j := producer; j < 256; j += 4 {
					if e := o.s.Complete(ctx, o.pages[j/128].Sequence, []int{j % 128}); e != nil {
						failures <- e
						return
					}
				}
			}(producer)
		}
		if cycle {
			continue
		}

		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			sourceID := fmt.Sprintf("native/owner-%d", i)
			backend := &next.SpinePageBackend{Store: o.s}
			for j := 0; j < cycles; j++ {
				w := o.work[j]
				repeated := projectionFamilyAt(families, i, j)

				_, e := o.s.CommitEffects(ctx, next.NativeEffects{Identity: fmt.Sprintf("report-%d", j), Edges: []report.URL{{URI: w.URL, Origin: w.Source}}, Visited: []string{w.URL}, Repeated: repeated})
				if e != nil {
					failures <- e
					return
				}
				at := time.Now()
				_, debt, e := o.s.ProjectReportPass(ctx, receiver, sourceID)
				maintenance[i] = append(maintenance[i], float64(time.Since(at).Nanoseconds())/1e6)
				if e != nil || debt != 0 {
					failures <- fmt.Errorf("projection debt/error: %d %v", debt, e)
					return
				}
				// Committed immutable-head reads are timed separately, including context
				// checks and actual page selection, while normal durable work is active.
				at = time.Now()
				heads, e := backend.ReadyOriginHeads(ctx, next.PageOriginHead{}, 16, next.BreadthFirst)
				if e == nil {
					for _, head := range heads {
						_, e = o.s.Frame(ctx, uint64(head.Sequence))
						if errors.Is(e, pebble.ErrNotFound) {
							e = nil
							continue
						}
						break
					}
				}
				selection[i] = append(selection[i], float64(time.Since(at).Nanoseconds())/1e6)
				if e != nil {
					failures <- e
					return
				}
			}
		}(i)
	}
	if cycle {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			together := os.Getenv("DELVER_SPINE_PROJECT_TOGETHER") == "true"
			sources := make([]next.SpineReportSource, len(owners))
			for i := range owners {
				sources[i] = next.SpineReportSource{Store: owners[i].s, Source: fmt.Sprintf("native/owner-%d", i)}
			}
			for j := 0; j < cycles; j++ {
				inputs := make(chan error, len(owners))
				for i := range owners {
					go func(i int) {
						o := &owners[i]
						w := o.work[j]
						repeated := projectionFamilyAt(families, i, j)

						_, e := o.s.CommitEffects(ctx, next.NativeEffects{Identity: fmt.Sprintf("report-%d", j), Edges: []report.URL{{URI: w.URL, Origin: w.Source}}, Visited: []string{w.URL}, Repeated: repeated})
						inputs <- e
					}(i)
				}
				for range owners {
					if e := <-inputs; e != nil {
						failures <- e
						return
					}
				}
				beforeStages := readStages()
				at := time.Now()
				if familySeparate {
					if !together {
						failures <- fmt.Errorf("split family comparison requires shared metadata projection")
						return
					}
					debt, e := splitCapturedReportProjection(ctx, receiver, sources, j)
					if e != nil || debt != 0 {
						failures <- fmt.Errorf("split projection debt/error: %d %v", debt, e)
						return
					}
				} else if together {
					debt, e := next.ProjectReportSourcesPass(ctx, receiver, sources)
					if e != nil || debt != 0 {
						failures <- fmt.Errorf("shared projection debt/error: %d %v", debt, e)
						return
					}
				} else {
					for _, source := range sources {
						_, debt, e := source.Store.ProjectReportPass(ctx, receiver, source.Source)
						if e != nil || debt != 0 {
							failures <- fmt.Errorf("serial projection debt/error: %d %v", debt, e)
							return
						}
					}
				}

				maintenance[0] = append(maintenance[0], float64(time.Since(at).Nanoseconds())/1e6)
				afterStages := readStages()
				for key, value := range afterStages {
					stageSamples[key] = append(stageSamples[key], float64(value-beforeStages[key])/1e6)
				}
				for i := range owners {
					at = time.Now()
					backend := &next.SpinePageBackend{Store: owners[i].s}
					heads, e := backend.ReadyOriginHeads(ctx, next.PageOriginHead{}, 16, next.BreadthFirst)
					if e == nil {
						for _, head := range heads {
							_, e = owners[i].s.Frame(ctx, uint64(head.Sequence))
							if errors.Is(e, pebble.ErrNotFound) {
								e = nil
								continue
							}
							break
						}
					}
					selection[i] = append(selection[i], float64(time.Since(at).Nanoseconds())/1e6)
					if e != nil {
						failures <- e
						return
					}
				}
				// Rotate ownership order without changing any source's ordering.
				sources = append(sources[1:], sources[0])
			}
		}()
	}

	close(start)
	wg.Wait()
	elapsed := time.Since(started)
	b.StopTimer()
	close(failures)
	for e := range failures {
		b.Fatal(e)
	}
	var passes, reads []float64
	metrics := []map[string]int64{}
	for i := range owners {
		o := &owners[i]
		passes = append(passes, maintenance[i]...)
		reads = append(reads, selection[i]...)
		metrics = append(metrics, o.s.WriteMetrics())
		pending, completed, _, _ := o.s.Counts()
		if pending != 256 || completed != 256 {
			b.Fatal("pending state changed", pending, completed)
		}
		rows, e := o.s.ReportEffects(ctx, 0, 128)
		if e != nil || len(rows) != 0 {
			b.Fatal("unretired metadata", len(rows), e)
		}
		var retained []next.Work
		for _, page := range o.pages[2:] {
			f, e := o.s.Frame(ctx, page.Sequence)
			if e != nil {
				b.Fatal(e)
			}
			retained = append(retained, f.Work...)
		}
		expected, _ := json.Marshal(o.work[256:])
		actual, _ := json.Marshal(retained)
		if string(expected) != string(actual) {
			b.Fatal("unrelated pending records changed")
		}
	}
	quantiles := func(samples []float64) map[string]float64 {
		samples = append([]float64(nil), samples...)
		sort.Float64s(samples)
		q := func(p float64) float64 { return samples[int(math.Ceil(float64(len(samples))*p))-1] }
		return map[string]float64{"p50_ms": q(.5), "p95_ms": q(.95), "p99_ms": q(.99), "max_ms": samples[len(samples)-1]}
	}
	stageQuantiles := map[string]map[string]float64{}
	for key, samples := range stageSamples {
		if len(samples) > 0 {
			stageQuantiles[key] = quantiles(samples)
		}
	}
	familyHash, familyRows := projectionFamilyHash(b, filepath.Join(root, "receiver.sqlite"))
	if len(families) > 0 {
		expected := map[string]bool{}
		for _, u := range families {
			for _, f := range u.Families {
				expected["family/"+f.ID] = true
			}
			for _, h := range u.Hosts {
				key := h.Host
				if key == "" {
					key = h.Site
				}
				expected["host/"+key] = true
			}
		}
		if familyRows != len(expected) {
			b.Fatalf("projection rows missing: %d != %d", familyRows, len(expected))
		}
	}
	result := map[string]interface{}{"family_projection_fixture_sha256": familyFixtureHash, "families_separate": familySeparate, "family_projection_hash": familyHash, "family_projection_rows": familyRows, "stage_timings": stageQuantiles, "stage_samples_ms": stageSamples, "scope": "native projection+receiver+retirement, shared report DB, actual protected 2048-record cohort, no HTTP; selection is bounded head+frame read, not full worker selection", "source": source, "cycles_per_owner": cycles, "whole_cycle": cycle, "project_together": os.Getenv("DELVER_SPINE_PROJECT_TOGETHER") == "true", "passes": len(passes), "elapsed_seconds": elapsed.Seconds(), "maintenance": quantiles(passes), "head_and_frame_read": quantiles(reads), "maintenance_samples_ms": passes, "head_read_samples_ms": reads, "owner_metrics": metrics, "pending_records_unchanged": true, "projection_debt": 0}
	raw, _ := json.MarshalIndent(result, "", "  ")
	if output := os.Getenv("DELVER_FRONTIERLAB_MAINTENANCE_RESULT"); output != "" {
		if e = os.WriteFile(output, raw, 0600); e != nil {
			b.Fatal(e)
		}
	}
	b.ReportMetric(quantiles(passes)["p99_ms"], "projection-p99-ms")
}
