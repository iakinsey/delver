package originfrontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

func TestMigrationDiscoverySkipsVisitedPrefixWithoutSpendingAdmissionCapacity(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			q, _, _ := receiptExportFixture(t, shards, 400)
			visited := func(i int) message.FetcherRequest {
				return message.FetcherRequest{URI: fmt.Sprintf("http://receipt-site-%d.test/page/%d", i%257, i)}
			}
			var requests []message.FetcherRequest
			for i := 0; i < 112; i++ {
				requests = append(requests, visited(i*3))
			}
			requests = append(requests, message.FetcherRequest{URI: "http://new-migration-one.test/", Depth: 4, Hops: 2})
			for i := 112; i < 118; i++ {
				requests = append(requests, visited(i*3))
			}
			requests = append(requests, message.FetcherRequest{URI: "http://new-migration-two.test/", Depth: 2, Hops: 1}, visited(357))
			ctx := context.Background()
			consumed, admitted, err := q.DiscoverMigrationPage(ctx, requests, 1)
			if err != nil || consumed != 119 || admitted != 1 {
				t.Fatal("prefix filtering or capacity changed", consumed, admitted, err)
			}
			counts, err := q.Counts()
			if err != nil || counts["pending_and_active"] != 1 {
				t.Fatal("admitted more work than available capacity", counts, err)
			}
			// Retry the unacknowledged source prefix after its target commit.
			// The first pending input is suppressed, leaving capacity for the
			// next eligible record while retaining its traversal metadata.
			consumed, admitted, err = q.DiscoverMigrationPage(ctx, requests, 1)
			if err != nil || consumed != len(requests) || admitted != 1 {
				t.Fatal("replay stranded tail work", consumed, admitted, err)
			}
			counts, err = q.Counts()
			if err != nil || counts["pending_and_active"] != 2 {
				t.Fatal("lost work or replay duplicated active input", counts, err)
			}
			consumed, admitted, err = q.DiscoverMigrationPage(ctx, requests, 1)
			if err != nil || consumed != len(requests) || admitted != 0 {
				t.Fatal("completed handoff replay added work", consumed, admitted, err)
			}
		})
	}
}

func TestMigrationDiscoveryInputBoundsAndCancellation(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 1)
	ctx := context.Background()
	for _, capacity := range []int{0, -1, 129} {
		if _, _, err := q.DiscoverMigrationPage(ctx, []message.FetcherRequest{{URI: "http://bounded.test/"}}, capacity); err == nil {
			t.Fatal("invalid capacity accepted", capacity)
		}
	}
	if _, _, err := q.DiscoverMigrationPage(ctx, make([]message.FetcherRequest, 129), 1); err == nil {
		t.Fatal("unbounded source page accepted")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := q.DiscoverMigrationPage(canceled, []message.FetcherRequest{{URI: "http://bounded.test/"}}, 1); err == nil {
		t.Fatal("canceled source page admitted")
	}
}
