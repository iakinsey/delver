package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker/frontierworker"
)

func TestNativeWorkerPublishesThroughUnchangedDurableQueue(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s := workerStoreFixture(t, shards, 32, 32)
			ctx := context.Background()
			q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "isolated-native", MaxAttempts: 3, AcceptFrontierGenerations: true})
			if err != nil {
				t.Fatal(err)
			}
			defer q.(interface{ Close() error }).Close()
			if err = q.Start(); err != nil {
				t.Fatal(err)
			}
			publisher, err := frontierworker.New(frontierworker.Params{Store: s, Output: q, Strategy: "breadth_first", BatchSize: 8, LowWater: 8}, "publisher")
			if err != nil {
				t.Fatal(err)
			}
			publisher.SetProtection(s.policy)
			publisher.SetPublisherAdmission(true)
			for i := 0; i < 4; i++ {
				if err = s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://host%d.test/page", i)}); err != nil {
					t.Fatal(err)
				}
			}
			seen := map[string]bool{}
			for cycle := 0; cycle < 20 && len(seen) < 4; cycle++ {
				if _, err = publisher.OnMessageContext(ctx, types.Message{}); err != nil {
					t.Fatal(err)
				}
				select {
				case delivery := <-q.GetChannel():
					var request message.FetcherRequest
					if err = json.Unmarshal(delivery.Message, &request); err != nil {
						t.Fatal(err)
					}
					if seen[request.URI] {
						t.Fatal("duplicate delivery", request.URI)
					}
					seen[request.URI] = true
					if err = s.Outcome(message.FetcherResponse{FetcherRequest: request, Success: true, HTTPCode: 200}); err != nil {
						t.Fatal(err)
					}
					if err = q.EndTransaction(delivery, true); err != nil {
						t.Fatal(err)
					}
				case <-time.After(50 * time.Millisecond):
				}
			}
			if len(seen) != 4 {
				t.Fatal("ordinary publisher did not drain native frontier", len(seen))
			}
			counts, err := s.Counts()
			if err != nil || counts["pending_and_active"] != 0 {
				t.Fatal(counts, err)
			}
		})
	}
}

func TestNativeStagingRetainsCapacityDeferredWorkAndBetterPaths(t *testing.T) {
	s := workerStoreFixture(t, 4, 1, 1)
	ctx := context.Background()
	held := message.FetcherRequest{URI: "https://held.test/"}
	if err := s.Admit(ctx, held); err != nil {
		t.Fatal(err)
	}
	events := []message.FetcherRequest{{URI: "https://new.other.test/page", Origin: "https://source.test/", Depth: 5, Hops: 2}, {URI: "https://new.other.test/page", Origin: "https://source.test/", Depth: 1, Hops: 1}}
	if err := s.StageDiscovery(ctx, "same-delivery", events); err != nil {
		t.Fatal(err)
	}
	if err := s.StageDiscovery(ctx, "same-delivery", events); err != nil {
		t.Fatal("stage replay", err)
	}
	if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 0 {
		t.Fatal("capacity discarded staged work", n, err)
	}
	_, record, _, err := s.lookup(ctx, held.URI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Reserve(ctx, record.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: r.Request, Success: true, HTTPCode: 200}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, record, found, err := s.lookup(ctx, events[0].URI)
	if err != nil || !found || record.Candidate.Request.Depth != 1 || record.Candidate.Request.Hops != 1 {
		t.Fatal("deferred discovery or better path lost", record, found, err)
	}
}
