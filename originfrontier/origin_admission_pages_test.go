package originfrontier

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"path/filepath"
	"testing"
	"time"
)

func admissionFixture(n int) []Work {
	work := make([]Work, n)
	for i := range work {
		work[i] = Work{URL: fmt.Sprintf("http://fixture.test/%d", i), Origin: "http://fixture.test", Site: "fixture.test", Depth: i}
	}
	return work
}
func TestAdmissionPagesDoNotBuildURLRowsUntilPromotion(t *testing.T) {
	s, _, _ := originTestStore(t)
	ctx := context.Background()
	work := admissionFixture(17)
	for i := 0; i < 2; i++ {
		if _, err := s.Stage(ctx, work); err != nil {
			t.Fatal(err)
		}
	}
	pending, _, _, err := s.PendingCount(ctx)
	if err != nil || pending != 0 {
		t.Fatal("discovery built URL rows", pending, err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 17 {
		t.Fatal(n, err)
	}
	first, err := s.Promote(ctx, 8)
	if err != nil || len(first) != 8 {
		t.Fatal(first, err)
	}
	pending, _, _, err = s.PendingCount(ctx)
	if err != nil || pending != 8 {
		t.Fatal(pending, err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 9 {
		t.Fatal(n, err)
	}
	next, err := s.Promote(ctx, 8)
	if err != nil || len(next) != 8 || next[0].URL != work[8].URL {
		t.Fatal(next, err)
	}
	last, err := s.Promote(ctx, 8)
	if err != nil || len(last) != 1 || last[0].URL != work[16].URL {
		t.Fatal(last, err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if _, err = s.Promote(ctx, 9); err == nil {
		t.Fatal("unbounded promotion allowed")
	}
}
func TestAdmissionPromotionFailureRollsBackCursorAndActiveRecords(t *testing.T) {
	s, _, _ := originTestStore(t)
	ctx := context.Background()
	work := admissionFixture(8)
	if _, err := s.Stage(ctx, work); err != nil {
		t.Fatal(err)
	}
	if err := s.mutate(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER fail_admission_delete BEFORE DELETE ON admission_pages BEGIN SELECT RAISE(ABORT,'synthetic commit boundary'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Promote(ctx, 8); err == nil {
		t.Fatal("injected failure ignored")
	}
	pending, _, _, err := s.PendingCount(ctx)
	if err != nil || pending != 0 {
		t.Fatal("partial admission survived", pending, err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 8 {
		t.Fatal("cursor advanced before commit", n, err)
	}
	if err := s.mutate(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(`DROP TRIGGER fail_admission_delete`); return err }); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Promote(ctx, 8); err != nil || len(got) != 8 {
		t.Fatal(got, err)
	}
}
func TestAdmissionPurgeIncludesConsumedPrefixWithoutDoubleCounting(t *testing.T) {
	s, p, _ := originTestStore(t)
	ctx := context.Background()
	work := admissionFixture(4)
	work[0].URL = "http://blocked.test/page"
	work[0].Origin = "http://blocked.test"
	work[0].Site = "blocked.test"
	work[3].Source = work[0].URL
	if _, err := s.Stage(ctx, work); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Promote(ctx, 2); err != nil {
		t.Fatal(err)
	}
	_, err := p.Trigger(work[0].URL, "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	match := func(raw string) bool { return raw == work[0].URL }
	if _, _, _, err := s.CleanupAdmissionPage(ctx, 0, match, false); err == nil {
		t.Fatal("consumed copy ignored")
	}
	if _, n, _, err := s.CleanupAdmissionPage(ctx, 0, match, true); err != nil || n != 4 {
		t.Fatal(n, err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 2 {
		t.Fatal("consumed prefix decremented twice", n, err)
	}
	got, err := s.Promote(ctx, 8)
	if err != nil || len(got) != 2 || got[1].Source != "" {
		t.Fatal(got, err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestColdEventQueuePreservesBetterPendingPathsWithoutRestagingDuplicates(t *testing.T) {
	s, p, _ := originTestStore(t)
	ctx := context.Background()
	q, err := NewReadyQueueRAM([]*Core{NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: HostDiverse, Policy: p, MaxPending: 16, HistoryBytes: 4096, Stores: []originLedger{s}, ColdEvents: true})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	original := message.FetcherRequest{URI: "http://fixture.test/page", Depth: 8, Hops: 4}
	if _, err = q.Discover(ctx, []message.FetcherRequest{original}, false); err != nil {
		t.Fatal(err)
	}
	if pending, _, _, _ := s.PendingCount(ctx); pending != 0 {
		t.Fatal("cold discovery created active rows", pending)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = q.Discover(ctx, []message.FetcherRequest{original}, false); err != nil {
		t.Fatal(err)
	}
	if n, err := s.StagedCount(ctx); err != nil || n != 1 {
		t.Fatal("duplicate appended", n, err)
	}
	better := original
	better.Hops = 2
	if _, err = q.Discover(ctx, []message.FetcherRequest{better}, false); err != nil {
		t.Fatal(err)
	}
	rows, err := s.HeadWork(ctx, "http://fixture.test", BreadthFirst, 1)
	if err != nil || len(rows) != 1 || rows[0].Hops != 2 {
		t.Fatal("better known path deferred", rows, err)
	}
	// Old staged provenance cannot overwrite the better active path.
	if _, err = s.Promote(ctx, 8); err != nil {
		t.Fatal(err)
	}
	rows, err = s.HeadWork(ctx, "http://fixture.test", BreadthFirst, 1)
	if err != nil || len(rows) != 1 || rows[0].Hops != 2 {
		t.Fatal(rows, err)
	}
}

func TestColdEventQueueDrainsEveryTraversalAndRestarts(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			s, p, _ := originTestStore(t)
			ctx := context.Background()
			opts := ReadyQueueOptions{Key: t.Name(), Strategy: strategy, Policy: p, MaxPending: 8, HistoryBytes: 4096, ResidentHeads: true, Stores: []originLedger{s}, ColdEvents: true}
			open := func() *ReadyQueue {
				q, err := NewReadyQueueRAM([]*Core{NewCore()}, opts)
				if err != nil {
					t.Fatal(err)
				}
				return q
			}
			q := open()
			defer func() { q.Close() }()
			requests := make([]message.FetcherRequest, 40)
			for i := range requests {
				requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://s%d.test/%d", i%10, i), Depth: i % 7}
			}
			if _, err := q.Discover(ctx, requests, false); err != nil {
				t.Fatal(err)
			}
			if err := q.Start(); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for i := 0; i < 40; i++ {
				if i == 5 {
					if err := q.Close(); err != nil {
						t.Fatal(err)
					}
					q = open()
					if err := q.Start(); err != nil {
						t.Fatal(err)
					}
				}
				m := readyGet(t, q)
				var request message.FetcherRequest
				if err := json.Unmarshal(m.Message, &request); err != nil {
					t.Fatal(err)
				}
				if seen[request.URI] {
					t.Fatal("completed work reexecuted", request.URI)
				}
				seen[request.URI] = true
				if err := q.EndTransaction(m, true); err != nil {
					t.Fatal(err)
				}
				counts, err := q.Counts()
				if err != nil {
					t.Fatal(err)
				}
				if counts["pending"]+counts["staged"]+counts["leased"]+counts["completed"] != 40 {
					t.Fatal("work disappeared", counts)
				}
				if counts["resident_pending"]+counts["leased"] > 8 {
					t.Fatal("admission limit exceeded", counts)
				}
			}
			counts, err := q.Counts()
			if err != nil || counts["staged"] != 0 || counts["pending"] != 0 || counts["completed"] != 40 || q.Health() != "" {
				t.Fatal(counts, err, q.Health())
			}
		})
	}
}

func TestAdmissionPagesMoveWithShardAndFenceOldOwner(t *testing.T) {
	s, p, _ := originTestStore(t)
	ctx := context.Background()
	work := admissionFixture(12)
	if _, err := s.Stage(ctx, work); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Promote(ctx, 3); err != nil {
		t.Fatal(err)
	}
	before, err := s.Digest(ctx)
	if err != nil || before.Requests != 3 || before.StagedRequests != 9 || before.StagedPages != 1 {
		t.Fatal(before, err)
	}
	handoff, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Stage(ctx, work[:1]); !errors.Is(err, ErrFenced) {
		t.Fatal("frozen owner appended", err)
	}
	dest := filepath.Join(t.TempDir(), "moved.sqlite")
	if err = s.ExportFrozen(ctx, dest); err != nil {
		t.Fatal(err)
	}
	adopted, err := AdoptFrozenOriginStore(ctx, dest, "new-owner", handoff, 4, p)
	if err != nil {
		t.Fatal(err)
	}
	defer adopted.Close()
	after, err := adopted.Digest(ctx)
	if err != nil || before != after {
		t.Fatal("movement changed active/cold state", before, after, err)
	}
	if _, err = adopted.Promote(ctx, 8); err != nil {
		t.Fatal(err)
	}
	if n, err := adopted.StagedCount(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = s.Promote(ctx, 1); !errors.Is(err, ErrFenced) {
		t.Fatal("old owner mutated after movement", err)
	}
}

func TestColdEventQueueFullCoolingSetDoesNotHideReadyOrigin(t *testing.T) {
	s, p, _ := originTestStore(t)
	ctx := context.Background()
	old := admissionFixture(8)
	if _, err := s.Offer(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := s.mutate(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE origins SET not_before=?", time.Now().Add(time.Hour).UnixNano())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	q, err := NewReadyQueueRAM([]*Core{NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: HostDiverse, Policy: p, MaxPending: 8, HistoryBytes: 4096, ResidentHeads: true, Stores: []originLedger{s}, ColdEvents: true})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: "http://ready.test/"}}, false); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-q.GetChannel():
		var request message.FetcherRequest
		if err = json.Unmarshal(m.Message, &request); err != nil || request.URI != "http://ready.test/" {
			t.Fatal(request, err)
		}
		if err = q.EndTransaction(m, true); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cooling retained work hid a ready origin behind the admission ceiling")
	}
}
