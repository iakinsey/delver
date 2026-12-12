package originfrontier

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/prometheus/client_golang/prometheus"
)

func TestNativeReadMetricsAggregateWithoutChangingMeaning(t *testing.T) {
	var a, b pebble.Metrics
	a.BlockCache.Hits, a.BlockCache.Misses, a.BlockCache.Size = 10, 3, 100
	b.BlockCache.Hits, b.BlockCache.Misses, b.BlockCache.Size = 20, 4, 200
	a.Filter.Hits, a.Filter.Misses = 7, 2
	b.Filter.Hits, b.Filter.Misses = 8, 5
	out := map[string]int64{}
	addNativeWALMetrics(out, &a)
	addNativeWALMetrics(out, &b)
	if out["native_block_cache_hits"] != 30 || out["native_block_cache_misses"] != 7 || out["native_block_cache_bytes"] != 300 || out["native_filter_avoided_block_reads"] != 15 || out["native_filter_unavoided_block_reads"] != 7 {
		t.Fatal(out)
	}
}

func TestWALHistogramAggregationPreservesBoundariesAndCounts(t *testing.T) {
	var a, b pebble.Metrics
	a.LogWriter.FsyncLatency = prometheus.NewHistogram(prometheus.HistogramOpts{Buckets: []float64{100, 200}})
	b.LogWriter.FsyncLatency = prometheus.NewHistogram(prometheus.HistogramOpts{Buckets: []float64{100, 200}})
	a.LogWriter.FsyncLatency.Observe(50)
	a.LogWriter.FsyncLatency.Observe(150)
	b.LogWriter.FsyncLatency.Observe(250)
	out := map[string]int64{}
	addNativeWALMetrics(out, &a)
	addNativeWALMetrics(out, &b)
	if out["native_wal_fsync_count"] != 3 || out["native_wal_fsync_sum_ns"] != 450 || out["native_wal_fsync_histograms"] != 2 || out["native_wal_fsync_histogram_errors"] != 0 {
		t.Fatal(out)
	}
	if out["native_wal_fsync_bucket_0_le_ns"] != 100 || out["native_wal_fsync_bucket_1_le_ns"] != 200 || out["native_wal_fsync_bucket_0_count"] != 1 || out["native_wal_fsync_bucket_1_count"] != 2 {
		t.Fatal("shard aggregation changed histogram bounds or cumulative counts", out)
	}
	// A different bucket layout must remain visibly unavailable instead of
	// producing a plausible but invalid percentile.
	var incompatible pebble.Metrics
	incompatible.LogWriter.FsyncLatency = prometheus.NewHistogram(prometheus.HistogramOpts{Buckets: []float64{100, 300}})
	incompatible.LogWriter.FsyncLatency.Observe(25)
	addNativeWALMetrics(out, &incompatible)
	if out["native_wal_fsync_histogram_errors"] != 1 || out["native_wal_fsync_count"] != 3 || out["native_wal_fsync_bucket_1_le_ns"] != 200 {
		t.Fatal("incompatible histogram contaminated measurements", out)
	}
}

func TestWALMetricsRemainAvailableAfterNativeQueueClose(t *testing.T) {
	q, _ := parallelRoutingQueue(t)
	before := q.Performance()
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	after := q.Performance()
	if before["native_wal_fsync_histograms"] != 4 || after["native_wal_fsync_histograms"] != 4 || after["native_wal_fsync_count"] < before["native_wal_fsync_count"] {
		t.Fatal("shutdown lost WAL measurements", before["native_wal_fsync_count"], after["native_wal_fsync_count"])
	}
}
