package originfrontier_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// Native shard retirement under concurrent durable completions. Inputs are a
// bounded, explicitly reported cohort of the protected real capture. No HTTP or
// worker executions occur; this is not a whole-pipeline acceptance benchmark.
func BenchmarkSpineCapturedRetirement(b *testing.B) {
	ctx := context.Background()
	for _, key := range []string{"DELVER_FRONTIERLAB_POLICY_DB", "DELVER_SPINE_POLICY_DIGEST", "DELVER_SPINE_CAPTURE", "DELVER_SPINE_CAPTURE_SHA256", "DELVER_SPINE_OWNERS_SHA256", "DELVER_SPINE_RECORDS_SHA256"} {
		if os.Getenv(key) == "" {
			b.Fatalf("missing required isolated fixture: %s", key)
		}
	}
	policy, err := protection.Open(os.Getenv("DELVER_FRONTIERLAB_POLICY_DB"))
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	digest := os.Getenv("DELVER_SPINE_POLICY_DIGEST")
	if len(digest) != 64 || policy.RecoveryPolicy().Digest != digest {
		b.Fatal("verified current protection required")
	}
	cores, source, err := capture.LoadProjection(ctx, os.Getenv("DELVER_SPINE_CAPTURE"), os.Getenv("DELVER_SPINE_CAPTURE_SHA256"), capture.Spec{Shards: 4, OwnersSHA256: os.Getenv("DELVER_SPINE_OWNERS_SHA256"), RecordsSHA256: os.Getenv("DELVER_SPINE_RECORDS_SHA256")}, digest)
	if err != nil {
		b.Fatal(err)
	}
	type owner struct {
		store       *next.SpineStore
		pages       []next.SpinePage
		work        []next.Work
		events      []next.ReportEffect
		root, token string
		buckets     []int
	}
	root := b.TempDir()
	layout, err := next.NewLayout(root, 4)
	if err != nil {
		b.Fatal(err)
	}
	owners := make([]owner, 4)
	var inputHashes []string
	for i := range owners {
		o := &owners[i]
		o.root = filepath.Join(root, fmt.Sprintf("owner-%d", i))
		o.token = layout.Shards[i].Token
		o.buckets = layout.Buckets(i)
		o.store, err = next.OpenSpineStore(o.root, o.token, o.buckets, 16, policy)
		if err != nil {
			b.Fatal(err)
		}
		defer func() { o.store.Close() }()
		rows := cores[i].Snapshot()
		if len(rows) < 512 {
			b.Fatal("captured owner needs 512 pending records")
		}
		o.work = rows[:512]
		for n := 0; n < 512; n += 128 {
			pages, e := o.store.Append(ctx, fmt.Sprintf("capture-%d-%d", i, n), o.work[n:n+128])
			if e != nil {
				b.Fatal(e)
			}
			o.pages = append(o.pages, pages...)
		}
		var edges []report.URL
		for n := 0; n < 256; n++ {
			w := o.work[n]
			edge := report.URL{URI: w.URL, Origin: w.Source}
			edges = append(edges, edge)
			e, err := o.store.CommitEffects(ctx, next.NativeEffects{Identity: fmt.Sprintf("captured-report-%d-%d", i, n), Edges: []report.URL{edge}})
			if err != nil {
				b.Fatal(err)
			}
			o.events = append(o.events, e)
		}
		// Commit actual edge metadata first, then the receiver's durable watermark.
		// A crash between these commits is replayable; retirement never precedes them.
		receiver, e := report.Open(filepath.Join(o.root, "receiver.sqlite"), false)
		if e != nil {
			b.Fatal(e)
		}
		receiver.SetProtection(policy)
		if e = receiver.Discover(ctx, edges); e == nil {
			_, e = receiver.ApplyRepeatedSource(ctx, "captured-owner", 0, int64(o.events[len(o.events)-1].Sequence), nil)
		}
		closeErr := receiver.Close()
		if e != nil {
			b.Fatal(e)
		}
		if closeErr != nil {
			b.Fatal(closeErr)
		}
		raw, _ := json.Marshal(o.work)
		sum := sha256.Sum256(raw)
		inputHashes = append(inputHashes, hex.EncodeToString(sum[:]))
	}
	cores = nil
	if b.N != 1 {
		b.Fatal("use -benchtime=1x; sample inventory is fixed at 1024 durable retirements")
	}
	normalProducers := 1
	if value := os.Getenv("DELVER_SPINE_NORMAL_PRODUCERS"); value != "" {
		normalProducers, err = strconv.Atoi(value)
		if err != nil || (normalProducers != 1 && normalProducers != 4) {
			b.Fatal("normal producers must be 1 or 4")
		}
	}
	var durations [4][]float64
	var beforeMetrics []map[string]int64
	for i := range owners {
		beforeMetrics = append(beforeMetrics, owners[i].store.WriteMetrics())
	}
	failures := make(chan error, 20)
	var wg sync.WaitGroup
	start := make(chan struct{})
	b.ResetTimer()
	at := time.Now()
	for i := range owners {
		o := &owners[i]
		wg.Add(1 + normalProducers)
		for worker := 0; worker < normalProducers; worker++ {
			go func(worker int) {
				defer wg.Done()
				<-start
				for n := worker; n < 256; n += normalProducers {
					if err := o.store.Complete(ctx, o.pages[n/128].Sequence, []int{n % 128}); err != nil {
						failures <- err
						return
					}
				}
			}(worker)
		}
		go func(i int) {
			defer wg.Done()
			<-start
			for _, event := range o.events {
				at := time.Now()
				cursor, removed, err := o.store.RetireReportEffects(ctx, event.Sequence)
				durations[i] = append(durations[i], float64(time.Since(at).Nanoseconds())/1e6)
				if err != nil {
					failures <- err
					return
				}
				if cursor != event.Sequence || removed != 1 {
					failures <- fmt.Errorf("retirement lost progress: %d %d", cursor, removed)
					return
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	elapsed := time.Since(at)
	b.StopTimer()
	close(failures)
	for err := range failures {
		b.Fatal(err)
	}
	var samples []float64
	var metrics []map[string]int64
	for i := range owners {
		o := &owners[i]
		samples = append(samples, durations[i]...)
		metrics = append(metrics, o.store.WriteMetrics())
		if err = o.store.Close(); err != nil {
			b.Fatal(err)
		}
		o.store, err = next.OpenSpineStore(o.root, o.token, o.buckets, 16, policy)
		if err != nil {
			b.Fatal(err)
		}
		pending, completed, _, _ := o.store.Counts()
		if pending != 256 || completed != 256 {
			b.Fatal("completion state changed", pending, completed)
		}
		events, e := o.store.ReportEffects(ctx, 0, 128)
		if e != nil || len(events) != 0 {
			b.Fatal("retirement debt remains", len(events), e)
		}
		var retained []next.Work
		for _, page := range o.pages[2:] {
			frame, e := o.store.Frame(ctx, page.Sequence)
			if e != nil {
				b.Fatal(e)
			}
			retained = append(retained, frame.Work...)
		}
		expected, _ := json.Marshal(o.work[256:])
		actual, _ := json.Marshal(retained)
		if string(expected) != string(actual) {
			b.Fatal("unrelated pending records changed")
		}
		before := o.store.WriteMetrics()["commits"]
		for n := 0; n < 512; n += 128 {
			if _, e = o.store.Append(ctx, fmt.Sprintf("capture-%d-%d", i, n), o.work[n:n+128]); e != nil {
				b.Fatal(e)
			}
		}
		after, _, _, _ := o.store.Counts()
		if after != pending || o.store.WriteMetrics()["commits"] != before {
			b.Fatal("replay resurrected work or issued redundant syncs")
		}
	}
	sort.Float64s(samples)
	p := func(q float64) float64 { return samples[int(math.Ceil(float64(len(samples))*q))-1] }
	result := map[string]interface{}{"scope": "native retirement and completion component only; protected captured cohort; no HTTP", "source": source, "cohort_records": 2048, "normal_producers_per_owner": normalProducers, "cohort_hashes": inputHashes, "retirements": len(samples), "elapsed_seconds": elapsed.Seconds(), "p50_ms": p(.5), "p95_ms": p(.95), "p99_ms": p(.99), "max_ms": samples[len(samples)-1], "samples_ms": samples, "owner_metrics": metrics, "owner_metrics_before": beforeMetrics, "pending_records_unchanged": true, "restart_and_replay_passed": true}
	raw, _ := json.MarshalIndent(result, "", "  ")
	if output := os.Getenv("DELVER_FRONTIERLAB_MAINTENANCE_RESULT"); output != "" {
		if err = os.WriteFile(output, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(p(.99), "retirement-p99-ms")
}
