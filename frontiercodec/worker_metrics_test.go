package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestOutcomeTimingsSeparateNativeAndLegacyOwnership(t *testing.T) {
	s := preparedEvidenceFixture(t)
	defer s.evidence.Close()
	ctx := context.Background()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s.SetFlow(c)
	uri := "https://measured.example.test/page"
	if err = s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	_, record, found, err := s.lookup(ctx, uri)
	if err != nil || !found {
		t.Fatal("missing admitted request", err)
	}
	response := message.FetcherResponse{FetcherRequest: record.Candidate.Request, Success: true, HTTPCode: 200, ContentMD5: "0123456789abcdef0123456789abcdef", Header: map[string][]string{"Content-Type": {"text/html"}}}
	for i := 0; i < 2; i++ {
		if err = s.Outcome(response); err != nil {
			t.Fatal(err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.AccumulateAnalysis(cancelled, "cancelled", message.CompositeAnalysis{FetcherResponse: response}, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled outcome did not fail", err)
	}
	snapshot := c.Snapshot()
	if snapshot.Latencies["native_outcome_apply"].Count != 3 || snapshot.Latencies["native_outcome_projection"].Count != 2 {
		t.Fatal("outcome phases missing or mixed", snapshot.Latencies)
	}
	counts, err := s.evidence.Counts()
	if err != nil || counts["unique_html"] != 1 || counts["terminal_outcomes"] != 1 {
		t.Fatal("timing changed idempotent outcome projection", counts, err)
	}
}

func TestSelectionPhaseTimingsCoverStorageAndAdmission(t *testing.T) {
	s := preparedEvidenceFixture(t)
	defer s.evidence.Close()
	ctx := context.Background()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s.SetFlow(c)
	if err = s.Admit(ctx, message.FetcherRequest{URI: "https://selection.example.test/"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RepeatedDispatchStep(); err != nil {
		t.Fatal(err)
	}
	page, err := s.ScanOriginPublicationCandidates(ctx, "host_diverse", "", frontier.ScanCursor{}, 128, 128,
		func(message.FetcherRequest) (bool, error) { return true, nil },
		func(string) (int, error) { return 1, nil })
	if err != nil || len(page.Candidates) != 1 {
		t.Fatal("timed selection lost runnable work", page, err)
	}
	snapshot := c.Snapshot()
	for _, name := range []string{"native_select_turn", "native_select_capacity", "native_select_heads", "native_select_record", "native_select_trap", "native_select_ready"} {
		if snapshot.Latencies[name].Count == 0 {
			t.Error("selection phase absent", name)
		}
	}
}

func TestWorkerMetricsKeepCommittedReadViewsAndReportSyncs(t *testing.T) {
	s := workerStoreFixture(t, 4, 8, 8)
	ctx := context.Background()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s.SetFlow(c)
	// Reattachment must unwrap the existing observer, not count each commit twice.
	s.SetFlow(c)
	if err = s.Admit(ctx, message.FetcherRequest{URI: "https://measured.example.test/"}); err != nil {
		t.Fatal(err)
	}
	snapshot := c.Snapshot()
	if snapshot.Counters["timing_frontier_native_commit_count"] < 1 {
		t.Fatal("native synchronous commits were not measured", snapshot.Counters)
	}
	rows, _, err := s.Pending(ctx, "", 8)
	if err != nil || len(rows) != 1 {
		t.Fatal("instrumentation changed committed read behavior", len(rows), err)
	}
}

func TestDiscoveryAdmissionCountersDistinguishDeferredWork(t *testing.T) {
	s := workerStoreFixture(t, 1, 1, 1)
	c, err := flow.New(context.Background(), t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s.SetFlow(c)
	cases := map[string]error{"accepted": nil, "capacity": frontier.ErrCapacity, "trap": frontier.ErrTrapExcluded, "evidence": errPreparedEvidenceChanged, "policy": protection.ErrBlocked}
	for _, err := range cases {
		if err != nil {
			err = fmt.Errorf("wrapped: %w", err)
		}
		s.measureDiscoveryAdmission(err)
	}
	s.measureDiscoveryAdmission(context.Canceled)
	for _, name := range []string{"publication_discovery_admission_accepted", "publication_discovery_deferred_capacity", "publication_discovery_deferred_trap", "publication_discovery_deferred_evidence", "publication_discovery_policy_rejected"} {
		if c.Snapshot().Counters[name] != 1 {
			t.Error("missing or mixed admission outcome", name)
		}
	}
}

func TestWorkerMetricsSurviveShardMovement(t *testing.T) {
	s := workerStoreFixture(t, 2, 8, 8)
	ctx := context.Background()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s.SetFlow(c)
	uri := "https://moved.example.test/"
	owner, err := s.lab.routeCapturedSite("example.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.lab.MoveShard(ctx, owner); err != nil {
		t.Fatal(err)
	}
	count := c.Snapshot().Counters["timing_frontier_native_commit_count"]
	if err = s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	if c.Snapshot().Counters["timing_frontier_native_commit_count"] <= count {
		t.Fatal("shard movement detached synchronous-commit instrumentation")
	}
}

func TestNativeAdmissionAndStagingPhaseMetrics(t *testing.T) {
	s := workerStoreFixture(t, 4, 16, 16)
	ctx := context.Background()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s.SetFlow(c)
	requests := []message.FetcherRequest{{URI: "https://first.example.test/a"}, {URI: "https://second.example.test/b"}}
	for _, err := range s.AdmitBatch(ctx, requests) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = s.StageDiscovery(ctx, "timed-delivery", []message.FetcherRequest{{URI: "https://third.example.test/c", Origin: requests[0].URI}}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DrainDiscovery(ctx, 16); err != nil {
		t.Fatal(err)
	}
	snapshot := c.Snapshot()
	for _, name := range []string{"native_admission_prepare", "native_admission_owner_wait", "native_admission_build", "native_admission_flush", "native_stage_identity", "native_stage_commit", "native_discovery_load"} {
		if snapshot.Counters["timing_"+name+"_count"] == 0 {
			t.Error("missing bounded phase metric", name)
		}
	}
}
