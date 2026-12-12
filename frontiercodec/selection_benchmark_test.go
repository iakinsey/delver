package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Diagnostic control for the oracle wait reproduced on Wheatley. Kept in the
// test binary only; production has no option to select this known slow path.
type uncachedBadgerReader struct{ *Badger }
type uncachedBadgerView struct{ *badgerReadView }

func (s uncachedBadgerReader) ReadView(ctx context.Context) (ReadView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := s.db.NewTransaction(false)
	return uncachedBadgerView{&badgerReadView{tx: tx, snapshot: &badgerCommittedSnapshot{tx: tx}}}, nil
}
func (v uncachedBadgerView) Close() error { v.tx.Discard(); return nil }

// This measures the complete bounded head merge and selected payload reads
// while real synchronous mutations run. It is not a useful-HTML benchmark.
func BenchmarkCapturedConcurrentSelection(b *testing.B) {
	l, err := Open(os.Getenv("DELVER_FRONTIERLAB_ROOT"))
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	if os.Getenv("DELVER_FRONTIERLAB_READS") == "uncached" {
		for _, shard := range l.shards {
			s, ok := shard.engine.(*Badger)
			if !ok {
				b.Fatal("uncached oracle control requires Badger")
			}
			shard.engine = uncachedBadgerReader{s}
		}
	}
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_INPUT"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	groups := make([][]Pending, len(l.shards))
	seen := map[string]bool{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	for scanner.Scan() {
		row, err := ProjectPrimary(scanner.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		if !row.Queued || seen[row.Origin] {
			continue
		}
		seen[row.Origin] = true
		owner, err := l.routeCapturedSite(row.Site)
		if err != nil {
			b.Fatal(err)
		}
		groups[owner.Shard] = append(groups[owner.Shard], row)
	}
	if err := scanner.Err(); err != nil {
		b.Fatal(err)
	}
	if len(seen) == 0 {
		b.Fatal("captured pending origins required")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failures := make(chan error, len(groups))
	startedWrites := make(chan struct{}, len(groups))
	var committedWrites atomic.Uint64
	var writers sync.WaitGroup
	activeWriters := 0
	for shard, rows := range groups {
		if len(rows) == 0 {
			continue
		}
		writers.Add(1)
		activeWriters++
		go func(shard int, rows []Pending) {
			defer writers.Done()
			clock := time.NewTicker(100 * time.Millisecond)
			defer clock.Stop()
			for step := 0; ; step++ {
				select {
				case <-ctx.Done():
					return
				case <-clock.C:
				}
				for i := range rows {
					var metadata map[string]json.RawMessage
					if err := json.Unmarshal(rows[i].Payload, &metadata); err != nil {
						failures <- err
						return
					}
					reason := "timeout"
					if step%2 == 0 {
						reason = "connection"
					}
					metadata["last_failure"], _ = json.Marshal(reason)
					rows[i].Payload, _ = json.Marshal(metadata)
				}
				err := l.WithOwner(l.manifest.Owners[shard], func(e Engine) error { return (HotCold{e}).Apply(context.Background(), rows) })
				if err != nil {
					failures <- err
					return
				}
				committedWrites.Add(1)
				if step == 0 {
					startedWrites <- struct{}{}
				}
			}
		}(shard, rows)
	}
	for i := 0; i < activeWriters; i++ {
		select {
		case <-startedWrites:
		case err := <-failures:
			b.Fatal(err)
		}
	}
	writesBefore := committedWrites.Load()
	var timings []int64
	var window time.Duration
	if value := os.Getenv("DELVER_FRONTIERLAB_SELECT_WINDOW"); value != "" {
		window, err = time.ParseDuration(value)
		if err != nil || window < time.Second || window > time.Minute || b.N != 1 {
			b.Fatal("selection window requires 1s–1m and -benchtime=1x")
		}
	}
	b.ResetTimer()
	measuredStart := time.Now()
	for i := 0; i < b.N || window > 0 && time.Since(measuredStart) < window; i++ {
		started := time.Now()
		scan, err := l.StartHeadScan(0, "b")
		if err != nil {
			b.Error(err)
			break
		}
		selected, err := l.SelectHeadPass(ctx, scan, 8, func(string) bool { return true })
		if err != nil {
			b.Error(err)
			break
		}
		if len(selected.Heads) == 0 {
			b.Error("no head selected from populated fixture")
			break
		}
		// Decode only selected payloads, from a fresh committed read. Production
		// reservation must additionally revalidate this generation and policy.
		for _, head := range selected.Heads {
			err = l.WithReadView(ctx, head.Owner, func(v Reader) error { _, err := LoadPending(ctx, v, head.Head.ID); return err })
			if err != nil {
				b.Error(err)
				break
			}
		}
		if err != nil {
			break
		}
		if len(timings) < 100000 {
			timings = append(timings, time.Since(started).Nanoseconds())
		}
	}
	b.StopTimer()
	measuredDuration := time.Since(measuredStart)
	measuredWrites := committedWrites.Load() - writesBefore
	cancel()
	writers.Wait()
	close(failures)
	for err := range failures {
		b.Error(err)
	}
	sort.Slice(timings, func(i, j int) bool { return timings[i] < timings[j] })
	if len(timings) > 0 {
		for name, fraction := range map[string]float64{"p50": .50, "p95": .95, "p99": .99, "max": 1} {
			index := int(float64(len(timings)-1) * fraction)
			b.ReportMetric(float64(timings[index])/1e6, name+"-ms")
		}
	}
	b.ReportMetric(float64(len(seen)), "pending_origins")
	b.ReportMetric(float64(measuredWrites), "concurrent_commits")
	b.ReportMetric(float64(len(timings))/measuredDuration.Seconds(), "selections/s")
	if output := os.Getenv("DELVER_FRONTIERLAB_LATENCIES"); output != "" {
		if !filepath.IsAbs(output) {
			b.Fatal("latency artifact requires an absolute private path")
		}
		value := map[string]interface{}{"scope": "head merge and eight payload reads only", "engine": l.manifest.Engine, "physical_shards": len(l.shards), "source_sha256": l.manifest.SourceSHA256, "pending_origins": len(seen), "duration_ns": measuredDuration.Nanoseconds(), "concurrent_commits": measuredWrites, "latencies_ns_sorted": timings}
		raw, err := json.Marshal(value)
		if err != nil {
			b.Fatal(err)
		}
		if err = os.WriteFile(output, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
}
