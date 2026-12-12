package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// This is the retained-state model gate, not a claim of 100 million completed
// network requests. Each retained URL uses the real canonical payload, exact
// lookup and synchronous transaction path. The million-URL lifecycle gate
// separately exercises reservations, delivery, outcomes, retry and expiry.
func TestOriginCatalogRetainedHistoryScale(t *testing.T) {
	if os.Getenv("DELVER_ORIGIN_HISTORY_SCALE") != "1" {
		t.Skip("explicit retained-URL scale workload")
	}
	root := os.Getenv("DELVER_VALIDATION_ROOT")
	require.NotEmpty(t, root)
	require.NoError(t, os.MkdirAll(root, 0700))
	limit := 100_000_000
	if raw := os.Getenv("DELVER_ORIGIN_HISTORY_LIMIT"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		require.NoError(t, err)
		require.GreaterOrEqual(t, limit, 1000)
	}
	path, err := os.MkdirTemp(root, "origin-retained-scale-")
	require.NoError(t, err)
	db, err := badger.Open(frontierOptions(path, 64))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, db.Close())
		if !t.Failed() {
			require.NoError(t, os.RemoveAll(path))
		} else {
			t.Logf("retained failing fixture: %s", path)
		}
	}()
	model := &originCatalogModel{db: db}
	active := 1024
	if raw := os.Getenv("DELVER_ORIGIN_ACTIVE_ORIGINS"); raw != "" {
		active, err = strconv.Atoi(raw)
		require.NoError(t, err)
		require.GreaterOrEqual(t, active, 128)
	}
	for start := 0; start < active; start += 128 {
		rows := make([]Candidate, 0, 128)
		for n := start; n < min(start+128, active); n++ {
			rows = append(rows, Candidate{Sequence: int64(n + 1), State: "pending", Discovered: 1, Request: message.FetcherRequest{URI: fmt.Sprintf("http://active-%04d.invalid/", n), Depth: n % 4}})
		}
		require.NoError(t, db.Update(func(tx *badger.Txn) error { return model.putBatch(tx, rows, 100) }))
	}
	reportPath := filepath.Join(root, filepath.Base(path)+".jsonl")
	report, err := os.OpenFile(reportPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	defer report.Close()
	pointer, err := json.Marshal(map[string]string{"report": reportPath, "fixture": path})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "origin-retained-scale-latest.json"), pointer, 0600))
	started := time.Now()
	emit := func(phase string, records int, extra map[string]interface{}) {
		runtime.GC()
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		require.Less(t, mem.HeapAlloc, uint64(512<<20))
		require.Less(t, residentBytes(), uint64(2<<30))
		row := map[string]interface{}{"phase": phase, "retained_urls": records, "active_origins": active, "heap_bytes": mem.HeapAlloc, "rss_bytes": residentBytes(), "seconds": time.Since(started).Seconds()}
		for k, v := range extra {
			row[k] = v
		}
		raw, e := json.Marshal(row)
		require.NoError(t, e)
		_, e = fmt.Fprintln(report, string(raw))
		require.NoError(t, e)
		require.NoError(t, report.Sync())
		t.Log(string(raw))
	}
	probe := func(records int) {
		latencies := map[string]interface{}{}
		for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
			elapsed := make([]time.Duration, 0, 100)
			examined := 0
			for sample := 0; sample < 100; sample++ {
				before := time.Now()
				rows, keys, e := model.candidates(context.Background(), strategy, 0, 100, 24, 256, nil)
				elapsed = append(elapsed, time.Since(before))
				require.NoError(t, e)
				require.Len(t, rows, 24)
				examined += keys
				for _, c := range rows {
					require.Equal(t, "pending", c.State)
					require.LessOrEqual(t, c.Sequence, int64(active))
				}
			}
			sort.Slice(elapsed, func(i, j int) bool { return elapsed[i] < elapsed[j] })
			latencies[strategy] = map[string]interface{}{"p50_ms": float64(elapsed[49]) / float64(time.Millisecond), "p95_ms": float64(elapsed[94]) / float64(time.Millisecond), "p99_ms": float64(elapsed[98]) / float64(time.Millisecond), "max_ms": float64(elapsed[99]) / float64(time.Millisecond), "examined_per_query": float64(examined) / 100}
			require.LessOrEqual(t, examined, 100*256, "history must not consume the active decoding budget")
		}
		// Verify exact current payloads, not just the ID allocation counter.
		require.NoError(t, db.View(func(tx *badger.Txn) error {
			for sample := 0; sample < min(records, 1024); sample++ {
				n := int64(sample) * int64(records) / int64(min(records, 1024))
				uri := fmt.Sprintf("http://retained.scale.invalid/%012d", n)
				_, c, e := model.lookupCandidate(tx, uri)
				if e != nil {
					return e
				}
				if c.Request.URI != uri || c.State != "completed" || c.Sequence != int64(active)+n+1 {
					return fmt.Errorf("retained state mismatch")
				}
			}
			return nil
		}))
		emit("selection", records, map[string]interface{}{"strategies": latencies, "disk_bytes": diskUsage(path)})
	}
	probe(0)
	next := 1_000_000
	for start := 0; start < limit; {
		end := min(start+128, limit, next)
		rows := make([]Candidate, 0, end-start)
		for n := start; n < end; n++ {
			rows = append(rows, Candidate{Sequence: int64(active + n + 1), State: "completed", Discovered: 1, Terminal: 1, Request: message.FetcherRequest{URI: fmt.Sprintf("http://retained.scale.invalid/%012d", n)}})
		}
		require.NoError(t, db.Update(func(tx *badger.Txn) error { return model.putBatch(tx, rows, 100) }))
		if end >= next || end == limit {
			probe(end)
			next *= 10
		} else if end%100_000 == 0 {
			emit("building", end, nil)
		}
		start = end
	}
	count := 0
	require.NoError(t, db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte("mc/url/")); it.ValidForPrefix([]byte("mc/url/")); it.Next() {
			count++
		}
		return nil
	}))
	require.Equal(t, limit+active, count)
	emit("complete", limit, map[string]interface{}{"complete": true, "canonical_payloads": count, "disk_bytes": diskUsage(path)})
}
