package flow

import (
	"context"
	"testing"
	"time"
)

func TestEvidencePhaseTimingsReachSnapshot(t *testing.T) {
	c, err := New(context.Background(), t.Name(), Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	names := []string{"frontier_projection_cursor", "frontier_projection_read", "frontier_projection_packing", "frontier_projection_write", "frontier_projection_retire", "frontier_analysis_commit", "frontier_report_projection", "frontier_extraction", "frontier_result_write", "frontier_page_write_wait", "frontier_page_write_begin", "frontier_page_write_apply", "frontier_page_write_commit", "native_select_turn", "native_select_capacity", "native_select_heads", "native_select_record", "native_select_trap", "native_select_ready", "native_outcome_apply", "native_outcome_projection", "evidence_serial_wait", "evidence_prepare_repeated", "evidence_prepare_gateway", "evidence_prepare_trap", "evidence_commit_wait", "evidence_commit"}
	names = append(names, "frontier_routing_pass", "frontier_routing_directory", "frontier_routing_age", "frontier_routing_completion_age", "frontier_routing_fresh_completion_age", "frontier_routing_prepare", "frontier_routing_target_commit", "frontier_routing_retire")
	names = append(names, "frontier_report_projection_active", "frontier_legacy_reclamation")
	names = append(names, "frontier_discovery_filter", "frontier_discovery_filter_owner", "frontier_discovery_history", "frontier_cleanup_receipt_index")
	names = append(names, "frontier_discovery_history_lookup", "frontier_discovery_history_remember", "frontier_history_hint_queue_wait", "frontier_history_hint_apply")
	names = append(names, "frontier_routing_fact_probe", "frontier_routing_native_pass", "frontier_routing_noop_pass", "frontier_routing_read", "frontier_routing_replay_probe")
	names = append(names, "frontier_lifecycle_maintenance", "frontier_maintenance_pass", "frontier_legacy_handoff", "frontier_trap_analysis", "frontier_trap_lookup", "frontier_trap_decisions", "frontier_repeated_analysis", "frontier_repeated_prepare", "frontier_source_publication", "frontier_family_lookup", "frontier_family_reconciliation")
	for _, name := range names {
		c.Measure(name, 2*time.Millisecond)
	}
	hintCounters := []string{"frontier_history_hint_queued", "frontier_history_hint_skipped", "frontier_history_hint_finished", "frontier_history_hint_rejected", "frontier_legacy_handoff_records"}
	for _, name := range hintCounters {
		c.Counter(name, 3)
	}
	c.Measure("unbounded/diagnostic/example", time.Second)

	snapshot := c.Snapshot()
	for _, name := range hintCounters {
		if snapshot.Counters[name] != 3 {
			t.Error("advisory work missing from bounded metrics", name)
		}
	}
	for _, name := range names {
		if snapshot.Counters["timing_"+name+"_count"] != 1 || snapshot.Latencies[name].Count != 1 {
			t.Error("evidence phase missing from runtime metrics", name)
		}
		if snapshot.Counters["timing_"+name+"_total_us"] != 2000 {
			t.Error("phase duration missing from window-delta counters", name)
		}
	}
	if _, ok := snapshot.Latencies["unbounded/diagnostic/example"]; ok {
		t.Fatal("unbounded metric name accepted")
	}
}

func TestTimingTotalsPreserveWindowDeltasAfterSampleReplacement(t *testing.T) {
	p := Default()
	p.MetricsSamples = 16
	c, err := New(context.Background(), t.Name(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 1; i <= 32; i++ {
		c.Measure("publisher_selection", time.Duration(i)*time.Millisecond)
	}
	a := c.Snapshot()
	if a.Counters["timing_publisher_selection_total_us"] != 528000 || a.Latencies["publisher_selection"].Mean != 24.5 {
		t.Fatal("total duration was confused with retained samples", a.Counters, a.Latencies)
	}
	c.Measure("publisher_selection", 1250*time.Microsecond)
	b := c.Snapshot()
	if b.Counters["timing_publisher_selection_total_us"]-a.Counters["timing_publisher_selection_total_us"] != 1250 {
		t.Fatal("duration delta lost work after the sample ring wrapped")
	}
}

// Acceptance over a long run must use exact totals, not just the last sample ring.
func TestMaintenanceThresholdCountSurvivesSampleWindow(t *testing.T) {
	p := Default()
	p.MetricsSamples = 16
	c, err := New(context.Background(), t.Name(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 1000; i++ {
		c.Measure("frontier_report_projection", 200*time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		c.Measure("frontier_report_projection", 200*time.Millisecond+time.Nanosecond)
	}
	s := c.Snapshot()
	if s.Counters["timing_frontier_report_projection_count"] != 1010 || s.Counters["timing_frontier_report_projection_over_200ms"] != 10 {
		t.Fatal("full-run acceptance count lost history", s.Counters)
	}
}
