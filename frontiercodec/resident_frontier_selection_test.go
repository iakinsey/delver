package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentWorkerSelectionMergesShardOrderingAndOriginCapacity(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, _, _ := residentFrontierFixture(t, shards)
			ctx := context.Background()
			s.params.MaxPending = 1000
			s.params.MaxPendingPerOrigin = 1000
			for i := 0; i < 24; i++ {
				if err := s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://a.test/page-%02d", i), Depth: (17 * i) % 11, Hops: 1}); err != nil {
					t.Fatal(err)
				}
			}
			all, _, err := s.Pending(ctx, "", 128)
			if err != nil {
				t.Fatal(err)
			}
			for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
				got, err := s.Candidates(ctx, strategy, "", 128)
				if err != nil {
					t.Fatal(err)
				}
				key := "b"
				if strategy == "depth_first" {
					key = "d"
				}
				if strategy == "host_diverse" || strategy == "adaptive" {
					key = "h"
				}
				want := append([]frontier.Candidate(nil), all...)
				sort.Slice(want, func(i, j int) bool {
					a, _ := candidateMetadata(CandidateRecord{ID: 1, Candidate: want[i]})
					b, _ := candidateMetadata(CandidateRecord{ID: 1, Candidate: want[j]})
					return bytes.Compare(a.Orders[key], b.Orders[key]) < 0
				})
				if len(got) != len(want) {
					t.Fatal(strategy, "missing work", len(got), len(want))
				}
				for i := range want {
					if got[i].Request.URI != want[i].Request.URI {
						t.Fatal(strategy, "wrong traversal", i, got[i].Request.URI, want[i].Request.URI)
					}
				}
			}
			// A host's binary-heap siblings cannot exceed its returned delivery capacity.
			page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", frontier.ScanCursor{}, 128, 128, nil, func(origin string) (int, error) { return 2, nil })
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int{}
			for _, c := range page.Candidates {
				counts[c.Request.Host]++
				if counts[c.Request.Host] > 2 {
					t.Fatal("origin capacity exceeded", counts)
				}
			}
			if counts["a.test"] != 2 {
				t.Fatal("did not expose second eligible same-origin request", counts)
			}
		})
	}
}
func TestResidentSelectionContinuesPastBusyOriginsWithoutReloadingPrefix(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	s.params.MaxPending = 1000
	for i := 0; i < 200; i++ {
		if err := s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://busy-%03d.test/", i)}); err != nil {
			t.Fatal(err)
		}
	}
	visits := map[string]int{}
	readyCalls := 0
	capacity := func(origin string) (int, error) {
		visits[origin]++
		if origin == "https://busy-199.test" {
			return 1, nil
		}
		return 0, nil
	}
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", frontier.ScanCursor{}, 128, 128, func(r message.FetcherRequest) (bool, error) { readyCalls++; return true, nil }, capacity)
	if err != nil || page.Complete || len(page.Candidates) != 0 {
		t.Fatal(page, err)
	}
	page, err = s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", page.Cursor, 128, 128, func(r message.FetcherRequest) (bool, error) { readyCalls++; return true, nil }, capacity)
	if err != nil || len(page.Candidates) != 1 || page.Candidates[0].Request.Host != "busy-199.test" {
		t.Fatal(page, err)
	}
	if readyCalls != 1 {
		t.Fatal("loaded busy-origin requests", readyCalls)
	}
	for origin, n := range visits {
		if n != 1 {
			t.Fatal("revisited parked prefix", origin, n)
		}
	}
}
func TestResidentSelectionReadinessErrorDoesNotLoseHeads(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 2)
	ctx := context.Background()
	synthetic := errors.New("synthetic capacity error")
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse"} {
		if _, err := s.ScanOriginPublicationCandidates(ctx, strategy, "", frontier.ScanCursor{}, 128, 128, nil, func(string) (int, error) { return 0, synthetic }); !errors.Is(err, synthetic) {
			t.Fatal(err)
		}
		got, err := s.Candidates(ctx, strategy, "", 128)
		if err != nil || len(got) != 4 {
			t.Fatal(strategy, len(got), err)
		}
	}
}
func TestResidentRetryPromotionPreservesIdentityAndRejectsOldAck(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	s.params.Retry = &frontier.RetryPolicy{Share: .2, Limit: 2, Base: flow.Duration(time.Second), Maximum: flow.Duration(4 * time.Second), FailureThreshold: 1, HostCooldown: flow.Duration(3 * time.Second), HostCooldownMax: flow.Duration(9 * time.Second), ProbeInterval: flow.Duration(time.Second)}
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Retryable: true, FailureClass: "transport"}); err != nil {
		t.Fatal(err)
	}
	now := s.now()
	s.clock = func() time.Time { return now.Add(3 * time.Second) }
	if err = s.DrainRetries(ctx, 128); err != nil {
		t.Fatal(err)
	}
	_, actor, _ := s.owner(c.Request.URI)
	current, err := actor.CurrentRequest(ctx, c.Request.URI)
	if err != nil || current.Record.ID != 1 || current.Record.Candidate.Sequence != c.Sequence || current.Record.Candidate.Request.Attempt != 1 || current.Record.Candidate.Request.RequestID == c.Request.RequestID || current.Record.Candidate.State != "pending" {
		t.Fatal(current, err)
	}
	if err = s.Published(c); err != nil {
		t.Fatal(err)
	}
	after, err := actor.CurrentRequest(ctx, c.Request.URI)
	if err != nil || after.Record.Candidate.State != "pending" || after.Record.Candidate.Request.RequestID != current.Record.Candidate.Request.RequestID {
		t.Fatal(after, err)
	}
	page, err := s.Candidates(ctx, "breadth_first", "", 128)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range page {
		found = found || v.Request.URI == c.Request.URI && v.Request.Attempt == 1
	}
	if !found {
		t.Fatal("retry absent from publisher", page)
	}
}

func TestResidentGlobalMergeMaterializesOnlyPublicationWindow(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, _, _ := residentFrontierFixture(t, shards)
			var originals []Engine
			var counters []*residentCountReads
			for _, physical := range s.lab.shards {
				physical.mu.Lock()
				originals = append(originals, physical.engine)
				counted := &residentCountReads{Engine: physical.engine}
				counters = append(counters, counted)
				physical.engine = counted
				physical.mu.Unlock()
			}
			defer func() {
				for i, physical := range s.lab.shards {
					physical.mu.Lock()
					physical.engine = originals[i]
					physical.mu.Unlock()
				}
			}()
			page, err := s.ScanOriginPublicationCandidates(context.Background(), "breadth_first", "", frontier.ScanCursor{}, 128, 1, nil, func(string) (int, error) { return 2, nil })
			if err != nil || len(page.Candidates) != 1 {
				t.Fatal(len(page.Candidates), err)
			}
			var metadata int64
			for _, counter := range counters {
				metadata += counter.metadata.Load()
			}
			// A revision-zero payload needs latest, record and cold-version point
			// reads. Losing shard heads must never trigger those reads.
			if metadata != 3 {
				t.Fatalf("wanted one publication, metadata point reads=%d", metadata)
			}
		})
	}
}
