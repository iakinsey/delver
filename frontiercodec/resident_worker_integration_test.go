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

func TestResidentOrdinaryWorkerPublishesAndCompletesDurableDeliveries(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, _, _ := residentFrontierFixture(t, shards)
			ctx := context.Background()
			s.params.OriginDelay = 0
			q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "isolated-resident", MaxAttempts: 3, AcceptFrontierGenerations: true})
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
			seen := map[string]bool{}
			for cycle := 0; cycle < 30 && len(seen) < 4; cycle++ {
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
				case <-time.After(30 * time.Millisecond):
				}
			}
			if len(seen) != 4 {
				t.Fatal("ordinary workers failed to drain", len(seen))
			}
			s.capacity.Lock()
			active := s.active
			s.capacity.Unlock()
			if active != 0 {
				t.Fatal("capacity leak", active)
			}
			got := residentAggregateCounts(t, s)
			if got.Outcomes != 4 {
				t.Fatal("missing outcome", got)
			}
		})
	}
}

func TestResidentIsolatedRecoveryReplaysUncopiedDeliveriesOnce(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	reserved, err := s.ReserveBatch(ctx, hints)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Published(reserved[0]); err != nil {
		t.Fatal(err)
	}
	uris := []string{hints[0].Request.URI, hints[1].Request.URI}
	for i := 0; i < 2; i++ {
		n, err := s.RecoverIsolatedDeliveries(ctx, uris)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if i == 0 {
			want = 2
		}
		if n != want {
			t.Fatal(n, want)
		}
	}
	for _, before := range reserved[:2] {
		_, actor, _ := s.owner(before.Request.URI)
		after, err := actor.CurrentRequest(ctx, before.Request.URI)
		if err != nil || after.Record.Candidate.State != "pending" || after.Record.Candidate.Sequence != before.Sequence || after.Record.Candidate.Request.RequestID == before.Request.RequestID || after.Record.Candidate.Request.FrontierGeneration == before.Request.FrontierGeneration {
			t.Fatal(after, err)
		}
		if err = s.Published(before); err != nil {
			t.Fatal(err)
		}
		if err = s.Outcome(message.FetcherResponse{FetcherRequest: before.Request, Success: true, HTTPCode: 200}); err != nil {
			t.Fatal(err)
		}
		current, err := actor.CurrentRequest(ctx, before.Request.URI)
		if err != nil || current.Record.Candidate.State != "pending" {
			t.Fatal("old isolated generation changed recovery", current, err)
		}
	}
}
