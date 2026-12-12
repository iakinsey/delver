package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeDispatchBudgetDurableReplayPurgeAndSettingChanges(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			path := filepath.Join(root, "native")
			options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, MaxDispatches: 1}
			q, e := OpenSpineQueue(ctx, path, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			defer func() { q.Close() }()
			work := []Work{{URL: "http://budget.test/a", Origin: "http://budget.test", Site: "budget.test"}, {URL: "http://budget.test/b", Origin: "http://budget.test", Site: "budget.test"}, {URL: "http://budget.test/c", Origin: "http://budget.test", Site: "budget.test"}}
			owner := q.ownerIndex("budget.test")
			s := q.backends[owner].(*SpinePageBackend).Store
			pages, e := s.Append(ctx, "initial", work)
			if e != nil {
				t.Fatal(e)
			}
			frame, e := s.Frame(ctx, pages[0].Sequence)
			if e != nil {
				t.Fatal(e)
			}
			var requests []Work
			for slot := range work {
				w, e := pageWork(frame, slot, q.owners[owner].pageID)
				if e != nil {
					t.Fatal(e)
				}
				requests = append(requests, w)
			}
			check := func(w Work, want bool) {
				t.Helper()
				got, e := q.claimDispatchBudget(ctx, w)
				if e != nil || got != want {
					t.Fatal("admission", got, want, e)
				}
			}
			check(requests[0], true)
			check(requests[0], true)
			check(requests[1], false)
			counts, e := q.Counts()
			if e != nil || counts["dispatched"] != 1 {
				t.Fatal("replay consumed credit", counts, e)
			}
			if e = q.Close(); e != nil {
				t.Fatal(e)
			}
			options.MaxDispatches = 2
			q, e = OpenSpineQueue(ctx, path, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			check(requests[1], true)
			check(requests[2], false)
			if e = q.PurgeMatching(ctx, func(uri string) bool { return uri == work[0].URL }); e != nil {
				t.Fatal(e)
			}
			if e = q.Close(); e != nil {
				t.Fatal(e)
			}
			// Removing a blocked delivery cannot refund a consumed request budget.
			// Turning the limit off keeps its durable accounting; raising it later
			// must therefore preserve work performed in the unlimited interval.
			options.MaxDispatches = 0
			q, e = OpenSpineQueue(ctx, path, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			counts, e = q.Counts()
			if e != nil || counts["dispatched"] != 2 {
				t.Fatal("purge refunded budget", counts, e)
			}
			check(requests[2], true)
			if e = q.Close(); e != nil {
				t.Fatal(e)
			}
			options.MaxDispatches = 2
			q, e = OpenSpineQueue(ctx, path, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			counts, e = q.Counts()
			if e != nil || counts["dispatched"] != 3 {
				t.Fatal("configuration change lost accounting", counts, e)
			}
			_, e = policy.Trigger(work[2].URL, "synthetic", "crawl", "run", 0)
			if e != protection.ErrBlocked {
				t.Fatal(e)
			}
			if _, e = q.claimDispatchBudget(ctx, requests[2]); e != protection.ErrBlocked {
				t.Fatal("late protection block bypassed", e)
			}
		})
	}
}

func TestNativeDispatchBudgetMigrationKeepsAlreadyPublishedCredit(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, MaxDispatches: 1}
	q, e := OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 4)
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	for n := 0; n < 2; n++ {
		if e = q.ImportLegacyDispatchCount(ctx, "source", 1); e != nil {
			t.Fatal(e)
		}
	}
	page := frontier.PrimaryMigrationPage{Scanned: 1, Done: true, Records: []frontier.ReplayPrimaryRecord{{ID: 7, Candidate: frontier.Candidate{State: "dispatched", Sequence: 7, Request: message.FetcherRequest{URI: "http://prepaid.test/page", RequestID: "original-request", FrontierGeneration: "original-generation"}}}}}
	if e = q.ImportPrimaryMigrationPage(ctx, "primary", page); e != nil {
		t.Fatal(e)
	}
	reader, e := q.OpenWorkExport(ctx, WorkExportCursor{})
	if e != nil {
		t.Fatal(e)
	}
	rows, _, _, e := reader.Next(ctx, 128)
	if e != nil {
		reader.Close()
		t.Fatal(e)
	}
	if e = reader.Close(); e != nil {
		t.Fatal(e)
	}
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	for n := 0; n < 2; n++ {
		allowed, e := q.claimDispatchBudget(ctx, rows[0].Work)
		if e != nil || !allowed {
			t.Fatal("restored delivery was charged twice", allowed, e)
		}
	}
	counts, e := q.Counts()
	if e != nil || counts["dispatched"] != 1 {
		t.Fatal("migration replay changed consumed budget", counts, e)
	}
	if e = q.ImportLegacyDispatchCount(ctx, "source", 2); e == nil {
		t.Fatal("changed checkpoint accepted")
	}
}

func TestNativeDispatchBudgetFailedCommitDoesNotSpendOrLoseWork(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, MaxDispatches: 1}
	q, e := OpenSpineQueue(ctx, path, options, 1)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { q.Close() }()
	s := q.backends[0].(*SpinePageBackend).Store
	pages, e := s.Append(ctx, "pending", []Work{{URL: "http://budget.test/", Origin: "http://budget.test", Site: "budget.test"}})
	if e != nil {
		t.Fatal(e)
	}
	frame, e := s.Frame(ctx, pages[0].Sequence)
	if e != nil {
		t.Fatal(e)
	}
	work, e := pageWork(frame, 0, q.owners[0].pageID)
	if e != nil {
		t.Fatal(e)
	}
	injected := errors.New("injected dispatch commit failure")
	s.commitBatch = func(*pebble.Batch) error { return injected }
	if _, e = q.claimDispatchBudget(ctx, work); !errors.Is(e, injected) {
		t.Fatal("failed commit accepted", e)
	}
	if q.dispatches.Load() != 0 {
		t.Fatal("failed commit consumed capacity")
	}
	_ = q.Close()
	q, e = OpenSpineQueue(ctx, path, options, 1)
	if e != nil {
		t.Fatal(e)
	}
	if q.dispatches.Load() != 0 {
		t.Fatal("restart recovered uncommitted credit")
	}
	allowed, e := q.claimDispatchBudget(ctx, work)
	if e != nil || !allowed {
		t.Fatal("failed claim lost work", allowed, e)
	}
	if q.dispatches.Load() != 1 {
		t.Fatal("successful replay did not consume one credit")
	}
}
