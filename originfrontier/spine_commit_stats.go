package originfrontier

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	dto "github.com/prometheus/client_model/go"
)

// Engine timings exclude our policy guards and preparation. Pebble's commit
// wait includes sequence publication and waiting for WAL sync; it is not a
// measurement of a bare fsync syscall. Counters remain bounded and body-free.
type spineCommitDetails struct {
	count, total, semaphore, walQueue, memtable, levelZero, rotation, wait atomic.Int64
	over200, waitOver200                                                   atomic.Int64
}

// Pebble measures this histogram directly around LogWriter's Sync call. It
// excludes waiting for the WAL flusher and commit visibility. Export existing
// bounded engine measurements, rather than adding a filesystem wrapper.
func addNativeWALMetrics(out map[string]int64, m *pebble.Metrics) {
	out["native_block_cache_hits"] += m.BlockCache.Hits
	out["native_block_cache_misses"] += m.BlockCache.Misses
	out["native_block_cache_bytes"] += m.BlockCache.Size
	// A filter hit means a data-block access was avoided, not that a URL
	// existed. Bloom positives still require the ordinary exact lookup.
	out["native_filter_avoided_block_reads"] += m.Filter.Hits
	out["native_filter_unavoided_block_reads"] += m.Filter.Misses
	out["native_wal_flush_work_ns"] += int64(m.LogWriter.WriteThroughput.WorkDuration)
	out["native_wal_bytes_written"] += int64(m.WAL.BytesWritten)
	if m.LogWriter.FsyncLatency == nil {
		return
	}
	metric := &dto.Metric{}
	if err := m.LogWriter.FsyncLatency.Write(metric); err != nil {
		out["native_wal_fsync_histogram_errors"]++
		return
	}
	h := metric.GetHistogram()
	if count, present := out["native_wal_fsync_bucket_count"]; present && count != int64(len(h.Bucket)) {
		out["native_wal_fsync_histogram_errors"]++
		return
	}
	for i, b := range h.Bucket {
		key := fmt.Sprintf("native_wal_fsync_bucket_%d_le_ns", i)
		if bound, present := out[key]; present && bound != int64(b.GetUpperBound()) {
			out["native_wal_fsync_histogram_errors"]++
			return
		}
	}
	out["native_wal_fsync_histograms"]++
	out["native_wal_fsync_count"] += int64(h.GetSampleCount())
	out["native_wal_fsync_sum_ns"] += int64(h.GetSampleSum())
	out["native_wal_fsync_bucket_count"] = int64(len(h.Bucket))
	for i, b := range h.Bucket {
		// Bounds describe the shared histogram and must never be summed.
		out[fmt.Sprintf("native_wal_fsync_bucket_%d_le_ns", i)] = int64(b.GetUpperBound())
		out[fmt.Sprintf("native_wal_fsync_bucket_%d_count", i)] += int64(b.GetCumulativeCount())
	}
}

func (d *spineCommitDetails) observe(s pebble.BatchCommitStats) {
	if s.TotalDuration <= 0 {
		return
	}
	d.count.Add(1)
	d.total.Add(s.TotalDuration.Nanoseconds())
	d.semaphore.Add(s.SemaphoreWaitDuration.Nanoseconds())
	d.walQueue.Add(s.WALQueueWaitDuration.Nanoseconds())
	d.memtable.Add(s.MemTableWriteStallDuration.Nanoseconds())
	d.levelZero.Add(s.L0ReadAmpWriteStallDuration.Nanoseconds())
	d.rotation.Add(s.WALRotationDuration.Nanoseconds())
	d.wait.Add(s.CommitWaitDuration.Nanoseconds())
	if s.TotalDuration > 200*time.Millisecond {
		d.over200.Add(1)
	}
	if s.CommitWaitDuration > 200*time.Millisecond {
		d.waitOver200.Add(1)
	}
}

func (d *spineCommitDetails) addMetrics(out map[string]int64) {
	out["native_engine_commits"] += d.count.Load()
	out["native_engine_commit_ns"] += d.total.Load()
	out["native_engine_semaphore_ns"] += d.semaphore.Load()
	out["native_engine_wal_queue_ns"] += d.walQueue.Load()
	out["native_engine_memtable_stall_ns"] += d.memtable.Load()
	out["native_engine_l0_stall_ns"] += d.levelZero.Load()
	out["native_engine_wal_rotation_ns"] += d.rotation.Load()
	out["native_engine_commit_wait_ns"] += d.wait.Load()
	out["native_engine_commits_over_200ms"] += d.over200.Load()
	out["native_engine_commit_wait_over_200ms"] += d.waitOver200.Load()
}
