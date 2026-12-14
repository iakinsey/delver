package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

// The native gate complements the retained legacy lifecycle gate. It exercises
// the actual resident/Pebble resource, native URL receipts and source routing;
// a passing legacy Badger test is not evidence for this storage implementation.
func TestNativeFrontierMillionLifecycle(t *testing.T) {
	if os.Getenv("DELVER_NATIVE_MILLION") != "1" {
		t.Skip("set DELVER_NATIVE_MILLION=1 for the native persistent lifecycle gate")
	}
	base := os.Getenv("DELVER_VALIDATION_ROOT")
	if base == "" {
		t.Fatal("DELVER_VALIDATION_ROOT must identify isolated persistent test storage")
	}
	n := 1000000
	if raw := os.Getenv("DELVER_NATIVE_URLS"); raw != "" {
		var err error
		n, err = strconv.Atoi(raw)
		if err != nil || n < 10000 {
			t.Fatal("DELVER_NATIVE_URLS must be at least 10000")
		}
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(base, "native-million-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !t.Failed() {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
		} else {
			t.Log("retained failing fixture", root)
		}
	}()
	ctx := context.Background()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	options := ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 512, HistoryBytes: 64 << 20, Policy: policy, ResidentHeads: true, NativeURLAccounting: true, NativeSourceRouting: true}
	var q *PagedQueue
	open := func(strategy Strategy) {
		options.Strategy = strategy
		if strategy == TrapSurvey {
			settings := trap.Default()
			settings.Expanded = trap.ExpandedDefault()
			options.Traps = &settings
		} else {
			options.Traps = nil
		}
		q, err = OpenSpineQueue(ctx, filepath.Join(root, "frontier"), options, 4)
		if err != nil {
			t.Fatal(err)
		}
		if err = q.BindReportProjection(ledger); err != nil {
			t.Fatal(err)
		}
	}
	closeQueue := func() {
		if err = q.Close(); err != nil {
			t.Fatal(err)
		}
		q = nil
	}
	defer func() {
		if q != nil {
			q.Close()
		}
	}()
	started := time.Now()
	baselineGoroutines := runtime.NumGoroutine()
	emit := func(phase string) {
		runtime.GC()
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		if mem.HeapAlloc >= 512<<20 {
			profile, e := os.Create(filepath.Join(base, "native-million-heap.pprof"))
			if e != nil {
				t.Fatal(e)
			}
			if e = pprof.WriteHeapProfile(profile); e != nil {
				t.Fatal(e)
			}
			if e = profile.Close(); e != nil {
				t.Fatal(e)
			}
			t.Fatalf("%s: live heap %d exceeds 512 MiB", phase, mem.HeapAlloc)
		}
		if phase == "million_pending" {
			profile, e := os.Create(filepath.Join(base, "native-million-heap.pprof"))
			if e != nil {
				t.Fatal(e)
			}
			if e = pprof.WriteHeapProfile(profile); e != nil {
				t.Fatal(e)
			}
			if e = profile.Close(); e != nil {
				t.Fatal(e)
			}
		}
		status, err := os.ReadFile("/proc/self/statm")
		if err != nil {
			t.Fatal("RSS guard requires /proc", err)
		}
		fields := strings.Fields(string(status))
		if len(fields) < 2 {
			t.Fatal("invalid RSS measurement")
		}
		pages, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		rss := pages * uint64(os.Getpagesize())
		if rss >= 2<<30 {
			t.Fatalf("%s: RSS %d exceeds 2 GiB", phase, rss)
		}
		row, _ := json.Marshal(map[string]interface{}{"phase": phase, "urls": n, "elapsed_seconds": time.Since(started).Seconds(), "heap_bytes": mem.HeapAlloc, "rss_bytes": rss, "goroutines": runtime.NumGoroutine()})
		t.Log(string(row))
	}
	uri := func(i int) string { return fmt.Sprintf("http://s%04d.invalid/page/%08d", i%1000, i) }
	open(HostDiverse)
	for start := 0; start < n; start += 128 {
		batch := make([]message.FetcherRequest, 0, 128)
		for i := start; i < min(n, start+128); i++ {
			batch = append(batch, message.FetcherRequest{URI: uri(i), Depth: i % 9, Hops: i % 3})
		}
		if _, err = q.Discover(ctx, batch, false); err != nil {
			t.Fatal(err)
		}
		if (start/128)%782 == 0 {
			emit("admission")
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != int64(n) {
		t.Fatal("unique discoveries lost", counts, err)
	}
	// The bounded fingerprint cache intentionally permits a revisit after
	// eviction. Count those versions explicitly rather than asserting a global
	// exact-URL deduplication contract that this frontier does not provide.
	replayVersions := 0
	for i := 0; i < 128; i++ {
		added, err := q.Discover(ctx, []message.FetcherRequest{{URI: uri(i), Depth: i % 9, Hops: i % 3}}, false)
		if err != nil {
			t.Fatal(err)
		}
		if added < 0 || added > 1 {
			t.Fatal("replay multiplied its input", added)
		}
		replayVersions += added
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != int64(n+replayVersions) {
		t.Fatal("replay ownership count mismatch", counts, replayVersions, err)
	}
	t.Logf("bounded-cache replay: inputs=128 new_versions=%d evictions=%d", replayVersions, counts["fingerprint_cache_evictions"])
	emit("million_pending")
	closeQueue()
	seen := map[string]bool{}
	completedTarget := 0
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive, TrapSurvey} {
		open(strategy)
		if strategy == TrapSurvey {
			// Exercise the real legacy-index upgrade over the million pending
			// records, rather than merely selecting unclassified legacy heads.
			done := false
			for pass := 0; pass < 100000; pass++ {
				worked, e := q.ProcessTrapMaintenance(ctx)
				if e != nil {
					t.Fatal(e)
				}
				if !worked {
					done = true
					break
				}
			}
			if !done {
				t.Fatal("pattern routing migration did not finish within bounded passes")
			}
			emit("pattern_index_migrated")
		}
		if err = q.Start(); err != nil {
			t.Fatal(err)
		}
		retried := false
		for i := 0; i < 128; i++ {
			select {
			case delivery := <-q.GetChannel():
				var request message.FetcherRequest
				if err = json.Unmarshal(delivery.Message, &request); err != nil {
					t.Fatal(err)
				}
				if seen[delivery.ID] {
					t.Fatal("completed delivery returned after restart", delivery.ID)
				}
				seen[delivery.ID] = true
				if strings.HasPrefix(request.URI, "http://s0999.invalid/") {
					completedTarget++
				}
				if !retried {
					retried = true
					// Queue failure retains the same durable request for replay.
					if err = q.EndTransaction(delivery, false); err != nil {
						t.Fatal(err)
					}
					delete(seen, delivery.ID)
					if strings.HasPrefix(request.URI, "http://s0999.invalid/") {
						completedTarget--
					}
					i--
					continue
				}
				if err = q.EndTransaction(delivery, true); err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("runnable work stalled", strategy)
			}
		}
		emit("restart_" + string(strategy))
		closeQueue()
	}
	open(HostDiverse)
	blocked := func(value string) bool { return site.Key(value) == "s0999.invalid" }
	if _, err = policy.Trigger("http://s0999.invalid/", "synthetic-scale-policy", "scale", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("protection trigger did not block")
	}
	if err = q.PurgeMatching(ctx, blocked); err != nil {
		t.Fatal(err)
	}
	if err = q.VerifyNoMatches(ctx, blocked); err != nil {
		t.Fatal(err)
	}
	counts, err = q.Counts()
	targets := (n-1-999)/1000 + 1
	if err != nil || counts["pending_and_active"] != int64(n+replayVersions-len(seen)-targets+completedTarget) {
		t.Fatal("purge changed unrelated pending work", counts, len(seen), err)
	}
	emit("purged")
	closeQueue()
	open(HostDiverse)
	if err = q.VerifyNoMatches(ctx, blocked); err != nil {
		t.Fatal("purge resurrected after restart", err)
	}
	after, err := q.Counts()
	if err != nil || after["pending_and_active"] != counts["pending_and_active"] {
		t.Fatal("restart changed pending count", counts, after, err)
	}
	closeQueue()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baselineGoroutines+40 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if runtime.NumGoroutine() > baselineGoroutines+40 {
		t.Fatal("native shutdown goroutine leak", baselineGoroutines, runtime.NumGoroutine())
	}
	emit("shutdown")
}
