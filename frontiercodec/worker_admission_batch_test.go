package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeAdmissionBatchSharesGlobalCapacityAcrossIndependentWriters(t *testing.T) {
	s := workerStoreFixture(t, 8, 16, 1)
	ctx := context.Background()
	requests := make([]message.FetcherRequest, 64)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("https://unique%d.test/page", i)}
	}
	results := s.AdmitBatch(ctx, requests)
	accepted := 0
	for _, err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, frontier.ErrCapacity) {
			t.Fatal(err)
		}
	}
	if accepted != 16 {
		t.Fatal("global capacity multiplied across shards", accepted)
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 16 || counts["current_retained_records"] != 16 || counts["admitted"] != 16 || s.active.Load() != 16 {
		t.Fatal("batch tickets or counters leaked", counts, s.active.Load(), err)
	}
}

func TestNativeAdmissionBatchCoalescesDuplicatePathsInsideCommit(t *testing.T) {
	s := workerStoreFixture(t, 4, 32, 1)
	ctx := context.Background()
	var requests []message.FetcherRequest
	for i := 0; i < 32; i++ {
		uri := fmt.Sprintf("https://duplicate%d.test/page", i)
		requests = append(requests, message.FetcherRequest{URI: uri, Depth: 5, Hops: 2}, message.FetcherRequest{URI: uri, Depth: 1, Hops: 1})
	}
	for _, err := range s.AdmitBatch(ctx, requests) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 32; i++ {
		_, record, found, err := s.lookup(ctx, requests[i*2].URI)
		if err != nil || !found || record.Candidate.Request.Depth != 1 || record.Candidate.Request.Hops != 1 {
			t.Fatal("batch lost better traversal", record, found, err)
		}
	}
	counts, err := s.Counts()
	if err != nil || counts["admitted"] != 32 || s.active.Load() != 32 {
		t.Fatal("duplicate consumed another slot", counts, s.active.Load(), err)
	}
}
