package flow

import (
	"context"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMetricsPersistAcrossRestartWithBoundedRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	c, err := New(context.Background(), t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	c.Record(200, true, true, "", time.Millisecond, 42, 40)
	c.Counter("storage_operations", 3)
	c.Counter("body_mapped", 5)
	c.Counter("body_buffered", 7)
	c.Counter("object_splice_bytes", 123456)
	c.Counter("object_buffered_bytes", 987654)
	c.Counter("publication_reservation_commits", 2)
	c.Counter("publication_empty_sites_skipped", 3)
	c.Counter("publication_candidate_tombstones", 4)
	c.Counter("publication_acknowledgment_commits", 2)
	for _, name := range []string{"publication_discovery_coalesced", "publication_discovery_noop_receipt_batches", "publication_discovery_noop_receipt_chunks", "publication_analysis_conflicts", "publication_analysis_conflict_fallbacks", "publication_analysis_size_fallbacks", "publication_analysis_group_batches", "publication_analysis_group_records", "publication_analysis_group_fallbacks", "publication_analysis_pending_overflow"} {
		c.Counter(name, 7)
		require.EqualValues(t, 7, c.Snapshot().Counters[name])
	}
	c.ReportHostDeferred(17)
	c.Measure("frontier_native_commit", 225*time.Millisecond)
	require.EqualValues(t, 1, c.Snapshot().Counters["timing_frontier_native_commit_count"])
	require.EqualValues(t, 1, c.Snapshot().Counters["timing_frontier_native_commit_over_200ms"])
	before := c.Snapshot()
	c.Close()
	c, err = New(context.Background(), t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	require.Equal(t, int64(1), c.Snapshot().Totals.Attempts)
	require.Equal(t, before.Counters, c.Snapshot().Counters)
	c.Close()
	require.NoError(t, os.WriteFile(path, []byte(`{"errors":{"unbounded":99,"timeout":2},"statuses":{"9999":99,"200":4},"counters":{"unknown":99,"storage_operations":8,"body_mapped":-1,"object_splice_bytes":-1,"timing_unbounded_custom_metric_count":99,"timing_publisher_selection_over_10ms_extra":99,"timing_publisher_selection_count":-1}}`), 0600))
	c, err = New(context.Background(), t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"timeout": 2}, c.Snapshot().Errors)
	require.Equal(t, map[int]int64{200: 4}, c.Snapshot().HTTPStatuses)
	require.Equal(t, map[string]int64{"storage_operations": 8}, c.Snapshot().Counters)
	c.Close()
	require.NoError(t, os.WriteFile(path, make([]byte, 65537), 0600))
	c, err = New(context.Background(), t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	require.Contains(t, c.Snapshot().LastAdjustment, "could not be restored")
	c.Close()
}

func TestOrderlyCloseCheckpointsAttemptsFinishingAfterParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	path := filepath.Join(t.TempDir(), "metrics.json")
	c, err := New(ctx, t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	c.Record(200, true, true, "", time.Millisecond, 1, 1)
	cancel()
	<-c.done
	// An admitted worker may finish after cancellation has stopped sampling, but
	// before the application's worker shutdown has reached Controller.Close.
	c.Record(0, false, false, "cancelled", time.Millisecond, 0, 0)
	c.Close()
	restored, err := New(context.Background(), t.Name()+"-restored", testPolicy(), nil, path)
	require.NoError(t, err)
	defer restored.Close()
	require.Equal(t, int64(2), restored.Snapshot().Totals.Attempts)
}

func TestTimingThresholdsAndObservationCountsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	c, err := New(context.Background(), t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	names := []string{"publisher_origin_heads", "publisher_selection_view_wait", "publisher_maintenance_view_wait", "attempt", "publisher_selection", "publisher_capacity", "publisher_maintenance", "publisher_maintenance_cycle", "publisher_maintenance_cycle_work", "publisher_scan_reserved", "publisher_scan_retries", "publisher_scan_normal", "publisher_scan_repeated", "publisher_discovery_read", "publisher_discovery_admit", "publisher_discovery_ack", "publisher_maintenance_routing", "publisher_maintenance_projection", "publisher_maintenance_parked", "publisher_maintenance_retries", "publisher_maintenance_recrawls", "publisher_maintenance_discovery"}
	names = append(names, "file_queue_put_wait", "file_queue_put_sync", "file_queue_receipt_wait", "file_queue_receipt_sync", "report_response", "report_redirect", "frontier_analysis", "analysis_queue_wait", "analysis_serial_wait", "analysis_snapshot_wait", "analysis_refresh_wait", "analysis_prepare_outcome", "analysis_prepare_gateway", "analysis_prepare_trap", "analysis_commit_wait", "analysis_commit")
	for _, name := range names {
		c.Measure(name, time.Millisecond)
		c.Measure(name, 101*time.Millisecond)
	}
	before := c.Snapshot()
	c.Close()
	c, err = New(context.Background(), t.Name(), testPolicy(), nil, path)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, before.Counters, c.Snapshot().Counters)
	for _, name := range names {
		// Rolling samples restart; cumulative threshold numerators and their
		// observation denominators must retain the same lifetime.
		require.NotContains(t, c.Snapshot().Latencies, name)
		c.Measure(name, 20*time.Millisecond)
		snapshot := c.Snapshot()
		require.EqualValues(t, 3, snapshot.Counters["timing_"+name+"_count"])
		require.EqualValues(t, 2, snapshot.Counters["timing_"+name+"_over_10ms"])
		require.EqualValues(t, 1, snapshot.Counters["timing_"+name+"_over_100ms"])
		require.EqualValues(t, int64(101*time.Millisecond), snapshot.Counters["timing_"+name+"_max_ns"])
		require.EqualValues(t, 1, snapshot.Latencies[name].Count)
	}
}
