package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func workerStoreFixture(t *testing.T, shards int, max, siteMax int) *WorkerStore {
	t.Helper()
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), shards, 64<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, owner := range m.Owners {
		if err = l.RebuildNativeCounts(ctx, owner, nil); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { policy.Close() })
	retention := frontier.DefaultRetention()
	retention.CompletedFor = 0
	retention.FailedFor = 0
	retention.DedupFor = 0
	s, err := NewWorkerStore(ctx, l, frontier.StoreParams{MaxPending: max, MaxPendingPerOrigin: siteMax, Retention: retention}, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWorkerStoreRetryCompletionAndLatePublication(t *testing.T) {
	s := workerStoreFixture(t, 4, 4, 4)
	ctx := context.Background()
	now := time.Unix(1800000000, 0)
	s.clock = func() time.Time { return now }
	s.params.Retry = &frontier.RetryPolicy{Share: .2, Limit: 1, Base: flow.Duration(100 * time.Millisecond), Maximum: flow.Duration(time.Second), FailureThreshold: 3, HostCooldown: flow.Duration(30 * time.Second), HostCooldownMax: flow.Duration(30 * time.Minute), ProbeInterval: flow.Duration(30 * time.Second)}
	uri := "https://retry.example.test/path"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	_, record, _, err := s.lookup(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Reserve(ctx, record.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: r.Request, Retryable: true, FailureClass: "timeout"}
	if err = s.Outcome(response); err != nil {
		t.Fatal(err)
	}
	if err = s.Published(r); err != nil {
		t.Fatal("late acknowledgment failed", err)
	}
	if err = s.Outcome(response); err != nil {
		t.Fatal("duplicate outcome failed", err)
	}
	_, record, _, err = s.lookup(ctx, uri)
	if err != nil || record.Candidate.State != "retry_wait" {
		t.Fatal(record.Candidate.State, err)
	}
	now = now.Add(time.Second)
	if err = s.DrainRetries(ctx, 128); err != nil {
		t.Fatal(err)
	}
	_, record, _, err = s.lookup(ctx, uri)
	if err != nil || record.Candidate.State != "pending" || record.Candidate.Request.Attempt != 1 || record.Candidate.Request.RequestID == r.Request.RequestID {
		t.Fatal("retry identity/timing lost", record.Candidate.State, err)
	}
	r, err = s.Reserve(ctx, record.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: r.Request, Success: true, HTTPCode: 200}); err != nil {
		t.Fatal(err)
	}
	if err = s.Published(r); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 0 || s.active.Load() != 0 {
		t.Fatal("completion leaked capacity", counts, s.active.Load(), err)
	}
}

func TestWorkerStoreAdmitsAndPublishesWithExistingContract(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s := workerStoreFixture(t, shards, 2, 1)
			ctx := context.Background()
			a := message.FetcherRequest{URI: "https://first.one.test/path", Depth: 2, Hops: 1}
			if err := s.Admit(ctx, a); err != nil {
				t.Fatal(err)
			}
			if err := s.Admit(ctx, message.FetcherRequest{URI: "https://sibling.one.test/path"}); !errors.Is(err, frontier.ErrCapacity) {
				t.Fatal("subdomain acquired a separate site budget", err)
			}
			if err := s.Admit(ctx, message.FetcherRequest{URI: "https://second.other.test/path"}); err != nil {
				t.Fatal(err)
			}
			if err := s.Admit(ctx, message.FetcherRequest{URI: "https://third.unrelated.test/path"}); !errors.Is(err, frontier.ErrCapacity) {
				t.Fatal("global capacity multiplied by shard count", err)
			}
			_, record, found, err := s.lookup(ctx, a.URI)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			if uint64(record.ID) < NewIDBase || record.Candidate.Sequence != 1 || record.Candidate.Request.URI != a.URI {
				t.Fatal("URL identity and traversal sequence were conflated", record.ID, record.Candidate.Sequence)
			}
			reserved, err := s.Reserve(ctx, record.Candidate)
			if err != nil || reserved.State != "reserved" {
				t.Fatal(reserved.State, err)
			}
			if _, err = s.Reserve(ctx, reserved); err != nil {
				t.Fatal("reservation replay failed", err)
			}
			if err = s.Published(reserved); err != nil {
				t.Fatal(err)
			}
			if err = s.Published(reserved); err != nil {
				t.Fatal("publication replay failed", err)
			}
			_, record, found, err = s.lookup(ctx, a.URI)
			if err != nil || !found || record.Candidate.State != "dispatched" {
				t.Fatal(found, record.Candidate.State, err)
			}
			counts, err := s.Counts()
			if err != nil || counts["pending_and_active"] != 2 || counts["reserved_publications"] != 0 {
				t.Fatal(counts, err)
			}
			if s.active.Load() != 2 {
				t.Fatal("failed admission leaked a ticket", s.active.Load())
			}
		})
	}
}

func TestBetterTraversalOutcomesHaveIndependentReplayIdentity(t *testing.T) {
	for _, completeFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(completeFirst), func(t *testing.T) {
			s := workerStoreFixture(t, 2, 8, 8)
			ctx := context.Background()
			evidence, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			evidence.SetProtection(s.policy)
			s.evidence = evidence
			record := func(r message.FetcherResponse) error {
				_, err := s.AccumulateAnalysis(ctx, "retained-upstream-output-id", message.CompositeAnalysis{FetcherResponse: r}, nil)
				return err
			}
			uri := "https://better.example.test/page"
			now := time.Now()
			s.clock = func() time.Time { return now }
			if err := s.Admit(ctx, message.FetcherRequest{URI: uri, Hops: 2, Depth: 4}); err != nil {
				t.Fatal(err)
			}
			_, old, _, err := s.lookup(ctx, uri)
			if err != nil {
				t.Fatal(err)
			}
			first, err := s.Reserve(ctx, old.Candidate)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Published(first); err != nil {
				t.Fatal(err)
			}
			response1 := message.FetcherResponse{FetcherRequest: first.Request, Success: true, HTTPCode: 200, ElapsedTimeMs: 10}
			if completeFirst {
				if err = record(response1); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.Admit(ctx, message.FetcherRequest{URI: uri, Hops: 1, Depth: 1}); err != nil {
				t.Fatal(err)
			}
			_, better, _, err := s.lookup(ctx, uri)
			if err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Second)
			second, err := s.Reserve(ctx, better.Candidate)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Published(second); err != nil {
				t.Fatal(err)
			}
			if first.Request.RequestID != second.Request.RequestID || first.Request.Attempt != second.Request.Attempt {
				t.Fatal("fixture did not exercise retained queue identity")
			}
			response2 := message.FetcherResponse{FetcherRequest: second.Request, Success: true, HTTPCode: 200, ElapsedTimeMs: 20}
			if !completeFirst {
				if err = record(response1); err != nil {
					t.Fatal("late earlier path", err)
				}
			}
			if err = record(response2); err != nil {
				t.Fatal("legitimate better-path outcome rejected", err)
			}
			if err = record(response1); err != nil {
				t.Fatal("earlier path replay", err)
			}
			if err = record(response2); err != nil {
				t.Fatal("better path replay", err)
			}
			forged := message.CompositeAnalysis{FetcherResponse: response2, Features: map[string]interface{}{"title": "changed analysis for same fetch"}}
			if _, err = s.AccumulateAnalysis(ctx, "retained-upstream-output-id", forged, nil); err == nil {
				t.Fatal("same fetch with changed evidence was accepted")
			}
			response2.ElapsedTimeMs++
			if err = record(response2); err == nil {
				t.Fatal("changed payload for same path was accepted")
			}
			counts, err := s.Counts()
			if err != nil || counts["pending_and_active"] != 0 || s.active.Load() != 0 {
				t.Fatal("outcome released capacity incorrectly", counts, s.active.Load(), err)
			}
		})
	}
}
