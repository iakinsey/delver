// Offline physical-store screen on protected captured pending metadata. No
// network clients or crawler workers are started. This is not live acceptance.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
)

type distribution struct {
	Count              int
	P50, P95, P99, Max float64
}

func dist(values []float64) distribution {
	if len(values) == 0 {
		return distribution{}
	}
	sort.Float64s(values)
	at := func(p float64) float64 { return values[int(p*float64(len(values)-1))] }
	return distribution{len(values), at(.5), at(.95), at(.99), values[len(values)-1]}
}

type shardResult struct {
	Shard, Rows  int
	Seconds      float64
	Transactions distribution
	Error        string
}

func run() error {
	pages := flag.Bool("page-events", false, "screen bounded durable events instead of URL rows")
	admissionOnly := flag.Bool("admission-only", false, "stop after durable admission and logical verification")
	root := flag.String("root", "", "isolated experiment root")
	projection := flag.String("projection", "", "verified private projection")
	projectionHash := flag.String("projection-sha256", "", "projection SHA256")
	policyPath := flag.String("policy", "", "private policy database")
	ownersHash := flag.String("owners-sha256", "", "captured owner hash")
	recordsHash := flag.String("records-sha256", "", "captured records hash")
	shards := flag.Int("shards", 4, "physical shards 1,2,4,8")
	duration := flag.Duration("duration", 30*time.Second, "read/write overlap screen")
	flag.Parse()
	if !strings.HasPrefix(filepath.Clean(*root), "/var/lib/delver-experiments/") {
		return errors.New("isolated experiment root required")
	}
	if *shards != 1 && *shards != 2 && *shards != 4 && *shards != 8 {
		return errors.New("invalid shard count")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	policy, err := protection.Open(*policyPath)
	if err != nil {
		return err
	}
	defer policy.Close()
	spec := capture.Spec{Shards: *shards, RememberHistory: true, OwnersSHA256: *ownersHash, RecordsSHA256: *recordsHash}
	cores, counts, err := capture.LoadProjection(ctx, *projection, *projectionHash, spec, policy.RecoveryPolicy().Digest)
	if err != nil {
		return err
	}
	pending := make([][]next.Work, *shards)
	for i, c := range cores {
		pending[i] = c.Snapshot()
	}
	cores = nil
	runtime.GC()
	if *pages {
		return screenPageEvents(ctx, *root, policy, pending)
	}
	stores := make([]*next.OriginStore, *shards)
	for i := range stores {
		buckets := []int{}
		for b := 0; b < 4096; b++ {
			if b%*shards == i {
				buckets = append(buckets, b)
			}
		}
		path := filepath.Join(*root, fmt.Sprintf("shard-%d.sqlite", i))
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			return errors.New("screen requires empty shard storage")
		}
		stores[i], err = next.OpenOriginStore(ctx, path, fmt.Sprintf("screen-owner-%d", i), buckets, 64 / *shards, policy)
		if err != nil {
			return err
		}
		defer stores[i].Close()
	}
	started := time.Now()
	done := make(chan shardResult, *shards)
	for i, s := range stores {
		go func(i int, s *next.OriginStore) {
			r := shardResult{Shard: i, Rows: len(pending[i])}
			started := time.Now()
			samples := []float64{}
			for offset := 0; offset < len(pending[i]); offset += 128 {
				end := min(offset+128, len(pending[i]))
				at := time.Now()
				if _, err := s.Offer(ctx, pending[i][offset:end]); err != nil {
					r.Error = err.Error()
					break
				}
				samples = append(samples, float64(time.Since(at))/float64(time.Millisecond))
			}
			r.Seconds = time.Since(started).Seconds()
			r.Transactions = dist(samples)
			done <- r
		}(i, s)
	}
	imports := []shardResult{}
	for range stores {
		r := <-done
		if r.Error != "" {
			return errors.New(r.Error)
		}
		imports = append(imports, r)
	}
	importSeconds := time.Since(started).Seconds()
	if *admissionOnly {
		var total int64
		for _, store := range stores {
			digest, err := store.Digest(ctx)
			if err != nil {
				return err
			}
			total += digest.Requests
		}
		if total != int64(counts.Active) {
			return fmt.Errorf("pending mismatch %d/%d", total, counts.Active)
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"scope": "admission-only screen; not queue or live acceptance", "model": "indexed-url-rows", "shards": *shards, "rows": total, "seconds": importSeconds, "imports": imports, "complete": true})
	}
	// Repeated removal/replay commits contend with directory reads on the real captured
	// working set. This first screen does not simulate HTTP or full queue delivery.
	readers := map[next.Strategy][]float64{}
	deadline := time.Now().Add(*duration)
	writes := make(chan error, *shards)
	for i, s := range stores {
		go func(i int, s *next.OriginStore) {
			rows := pending[i]
			if len(rows) == 0 {
				writes <- nil
				return
			}
			end := min(16, len(rows))
			ids := make([]uint64, end)
			for i, w := range rows[:end] {
				ids[i] = w.ID
			}
			for time.Now().Before(deadline) {
				if err := s.Remove(ctx, ids); err != nil {
					writes <- err
					return
				}
				if _, err := s.Offer(ctx, rows[:end]); err != nil {
					writes <- err
					return
				}
			}
			writes <- nil
		}(i, s)
	}
	for time.Now().Before(deadline) {
		for _, strategy := range []next.Strategy{next.BreadthFirst, next.DepthFirst, next.HostDiverse, next.Adaptive} {
			at := time.Now()
			for _, s := range stores {
				heads, err := s.Heads(ctx, strategy, 128, time.Now())
				if err != nil {
					return err
				}
				if len(heads) > 0 {
					if _, err = s.HeadWork(ctx, heads[0].Origin, strategy, 32); err != nil {
						return err
					}
				}
			}
			readers[strategy] = append(readers[strategy], float64(time.Since(at))/float64(time.Millisecond))
		}
	}
	for range stores {
		if err := <-writes; err != nil {
			return err
		}
	}
	digests := []next.OriginDigest{}
	total := int64(0)
	for _, s := range stores {
		digest, err := s.Digest(ctx)
		if err != nil {
			return err
		}
		digests = append(digests, digest)
		total += digest.Requests
	}
	if total != int64(counts.Active) {
		return fmt.Errorf("pending count mismatch: %d/%d", total, counts.Active)
	}
	samples := map[next.Strategy]distribution{}
	for k, v := range readers {
		samples[k] = dist(v)
	}
	runtime.GC()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"scope": "physical origin-store prototype only; no worker delivery, purge, full migration or live acceptance", "shards": *shards, "cache_budget_mib_total": 64, "capture": counts, "pending_rows": total, "import_seconds": importSeconds, "imports": imports, "read_with_full_sync_replay_ms": samples, "logical_digests": digests, "live_heap_bytes": memory.HeapAlloc, "goroutines": runtime.NumGoroutine(), "complete": true})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
