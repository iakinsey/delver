package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func originTestStore(t *testing.T) (*OriginStore, *protection.Policy, string) {
	t.Helper()
	root := t.TempDir()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	buckets := make([]int, 4096)
	for i := range buckets {
		buckets[i] = i
	}
	path := filepath.Join(root, "origin.sqlite")
	s, err := OpenOriginStore(context.Background(), path, "owner-one", buckets, 4, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, p, path
}
func TestOriginStoreMaintainsHeadsAndBetterPaths(t *testing.T) {
	s, _, _ := originTestStore(t)
	ctx := context.Background()
	rows := []Work{{URL: "http://fixture.test/deep", Origin: "http://fixture.test", Site: "fixture.test", Depth: 9, Hops: 4, Repeated: true}, {URL: "http://fixture.test/shallow", Origin: "http://fixture.test", Site: "fixture.test", Depth: 1, Hops: 2}}
	inserted, err := s.Offer(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		heads, err := s.Heads(ctx, strategy, 10, time.Now())
		if err != nil || len(heads) != 1 || heads[0].Pending != 2 {
			t.Fatal(heads, err)
		}
	}
	got, err := s.HeadWork(ctx, "http://fixture.test", BreadthFirst, 1)
	if err != nil || got[0].URL != rows[1].URL {
		t.Fatal(got, err)
	}
	got, err = s.HeadWork(ctx, "http://fixture.test", DepthFirst, 1)
	if err != nil || got[0].URL != rows[0].URL {
		t.Fatal(got, err)
	}
	better := rows[0]
	better.ID = 0
	better.Hops = 1
	better.Depth = 0
	better.Repeated = false
	merged, err := s.Offer(ctx, []Work{better})
	if err != nil || merged[0].ID != inserted[0].ID {
		t.Fatal(merged, err)
	}
	got, err = s.HeadWork(ctx, "http://fixture.test", BreadthFirst, 1)
	if err != nil || got[0].Depth != 0 || got[0].Repeated {
		t.Fatal(got, err)
	}
	if err = s.Remove(ctx, []uint64{inserted[0].ID}); err != nil {
		t.Fatal(err)
	}
	heads, err := s.Heads(ctx, BreadthFirst, 10, time.Now())
	if err != nil || heads[0].Pending != 1 || heads[0].Minimum != 1 || heads[0].Maximum != 1 {
		t.Fatal(heads, err)
	}
}
func TestOriginStoreHeadQueryUsesDirectoryIndex(t *testing.T) {
	s, _, _ := originTestStore(t)
	rows, err := s.read.Query(`EXPLAIN QUERY PLAN SELECT origin FROM origins WHERE pending>0 AND not_before=0 ORDER BY min_depth,min_id LIMIT 128`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	text := ""
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		text += detail + "\n"
	}
	if !strings.Contains(text, "ready_bfs") || strings.Contains(text, "TEMP B-TREE") {
		t.Fatal("head lookup scans/sorts accumulated URLs", text)
	}
}
func TestOriginStoreOwnershipAndIndependentPartitions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			stores := make([]*OriginStore, count)
			for n := 0; n < count; n++ {
				buckets := []int{}
				for b := 0; b < 4096; b++ {
					if b%count == n {
						buckets = append(buckets, b)
					}
				}
				path := filepath.Join(root, fmt.Sprintf("%d-%d.sqlite", count, n))
				stores[n], err = OpenOriginStore(ctx, path, fmt.Sprintf("owner-%d", n), buckets, 8/count, p)
				if err != nil {
					t.Fatal(err)
				}
				defer stores[n].Close()
			}
			row := Work{URL: "http://partition.test/a", Origin: "http://partition.test", Site: "partition.test"}
			owner := readyBucket(row.Site, count)
			got, err := stores[owner].Offer(ctx, []Work{row})
			if err != nil {
				t.Fatal(err)
			}
			if got[0].ID == 0 || got[0].MessageID == "" || got[0].RequestID == "" {
				t.Fatal("missing queue identity")
			}
			if count > 1 {
				if _, err = stores[(owner+1)%count].Offer(ctx, []Work{row}); !errors.Is(err, ErrFenced) {
					t.Fatal("wrong physical owner accepted work", err)
				}
			}
		})
	}
}

func TestOriginStorePhysicalMovementFencesOldOwner(t *testing.T) {
	s, p, _ := originTestStore(t)
	ctx := context.Background()
	rows := []Work{{URL: "http://move.test/one", Origin: "http://move.test", Site: "move.test", Depth: 1}, {URL: "http://move.test/two", Origin: "http://move.test", Site: "move.test", Depth: 2}}
	inserted, err := s.Offer(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.Digest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	handoff, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Freeze(ctx)
	if err != nil || again != handoff {
		t.Fatal("freeze replay changed ownership", again, err)
	}
	if _, err = s.Offer(ctx, rows[:1]); !errors.Is(err, ErrFenced) {
		t.Fatal("stale owner accepted mutation", err)
	}
	if _, err = s.Heads(ctx, BreadthFirst, 10, time.Now()); !errors.Is(err, ErrFenced) {
		t.Fatal("frozen owner returned live heads", err)
	}
	path := filepath.Join(t.TempDir(), "moved.sqlite")
	if err = s.ExportFrozen(ctx, path); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenOriginStore(ctx, path, "owner-two", handoff, 4, p)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	after, err := moved.Digest(ctx)
	if err != nil || after != before {
		t.Fatal("movement changed pending state", before, after, err)
	}
	more := rows[0]
	more.URL = "http://move.test/three"
	more.ID = 0
	got, err := moved.Offer(ctx, []Work{more})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ID == inserted[0].ID || got[0].ID == inserted[1].ID {
		t.Fatal("reused an ID after movement")
	}
	if err = s.Remove(ctx, []uint64{inserted[0].ID}); !errors.Is(err, ErrFenced) {
		t.Fatal("stale completion accepted", err)
	}
}

func TestOriginStoreCoolingOriginDoesNotHideSibling(t *testing.T) {
	s, _, _ := originTestStore(t)
	ctx := context.Background()
	now := time.Now()
	rows := make([]Work, 128)
	for i := range rows {
		rows[i] = Work{URL: fmt.Sprintf("http://a.fixture.test/%d", i), Origin: "http://a.fixture.test", Site: "fixture.test"}
	}
	if _, err := s.Offer(ctx, rows); err != nil {
		t.Fatal(err)
	}
	sibling := Work{URL: "http://b.fixture.test/ready", Origin: "http://b.fixture.test", Site: "fixture.test", Depth: 99}
	if _, err := s.Offer(ctx, []Work{sibling}); err != nil {
		t.Fatal(err)
	}
	if err := s.NotBefore(ctx, "http://a.fixture.test", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		heads, err := s.Heads(ctx, strategy, 1, now)
		if err != nil || len(heads) != 1 || heads[0].Origin != sibling.Origin {
			t.Fatal(strategy, heads, err)
		}
	}
	if work, err := s.HeadWork(ctx, rows[0].Origin, BreadthFirst, 128); err != nil || len(work) != 0 {
		t.Fatal("cooled work leaked into cache refill", len(work), err)
	}
	if n, err := s.WakeDue(ctx, now, 128); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if n, err := s.WakeDue(ctx, now.Add(2*time.Minute), 128); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if work, err := s.HeadWork(ctx, rows[0].Origin, BreadthFirst, 128); err != nil || len(work) != 128 {
		t.Fatal("cooldown did not recover", len(work), err)
	}
}

func TestOriginStoreDeliveryCacheSurvivesRestart(t *testing.T) {
	s, p, path := originTestStore(t)
	ctx := context.Background()
	w := Work{URL: "http://delivery.test/", Origin: "http://delivery.test", Site: "delivery.test"}
	stored, err := s.Offer(ctx, []Work{w})
	if err != nil {
		t.Fatal(err)
	}
	w = stored[0]
	out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w.URL}, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, w.ID, w.MessageID, []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	buckets := make([]int, 4096)
	for i := range buckets {
		buckets[i] = i
	}
	s, err = OpenOriginStore(ctx, path, "owner-one", buckets, 4, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.ReadyPage(ctx, w.Origin, BreadthFirst, 128)
	if err != nil || len(rows) != 1 || !rows[0].Saved || rows[0].Work.MessageID != w.MessageID || rows[0].Work.RequestID != w.RequestID || rows[0].Outputs[0].ID != out.ID {
		t.Fatal("delivery replay changed", rows, err)
	}
	if err = s.Finish(ctx, w.ID, w.MessageID, false, "controlled delivery error", 3); err != nil {
		t.Fatal(err)
	}
	rows, err = s.ReadyPage(ctx, w.Origin, BreadthFirst, 128)
	if err != nil || rows[0].Work.QueueAttempts != 1 || !rows[0].Saved {
		t.Fatal("retry lost delivery", rows, err)
	}
	if err = s.Finish(ctx, w.ID, w.MessageID, true, "", 3); err != nil {
		t.Fatal(err)
	}
	pending, failed, completed, err := s.PendingCount(ctx)
	if err != nil || pending != 0 || failed != 0 || completed != 1 {
		t.Fatal(pending, failed, completed, err)
	}
}
