package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func hotCleanupFixture(t *testing.T) (*PagedQueue, *report.Store, *protection.Policy) {
	t.Helper()
	policy, root := pageQueueFixture(t)
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { receiver.Close() })
	q, err := OpenSpineQueue(context.Background(), filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, NativeURLAccounting: true}, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	return q, receiver, policy
}

func TestHotCleanupAccountsProjectedAndUnprojectedReceipts(t *testing.T) {
	for _, projected := range []bool{false, true} {
		t.Run(fmt.Sprint(projected), func(t *testing.T) {
			ctx := context.Background()
			q, receiver, policy := hotCleanupFixture(t)
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			s := sources[0].Store
			input := NativeEffects{Identity: "original", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/"}, {URI: "http://keep.test/"}}, Visited: []string{"http://blocked.test/", "http://keep.test/"}}
			if _, err = s.CommitEffects(ctx, input); err != nil {
				t.Fatal(err)
			}
			if projected {
				drainNativeProjection(t, ctx, q)
				input.Identity = "pending-after-projection"
				if _, err = s.CommitEffects(ctx, input); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
				t.Fatal(err)
			}
			position, err := receiver.ReportSourceCheckpoint(ctx, sources[0].Source)
			if err != nil {
				t.Fatal(err)
			}
			backend := &SpinePageBackend{Store: s}
			_, _, _, err = backend.CleanupMetadata(ctx, uint64(position), func(uri string) bool { return site.Key(uri) == "blocked.test" }, true)
			if err != nil {
				t.Fatal(err)
			}
			drainNativeProjection(t, ctx, q)
			counts, err := receiver.Counts(ctx)
			if err != nil || counts.Known != 1 || counts.Visited != 1 {
				t.Fatal("projected counts differ", counts, err)
			}
			native, err := s.readURLCounts(ctx, "")
			if err != nil || native.Known != 1 || native.Visited != 1 {
				t.Fatal("native counts differ", native, err)
			}
			if err = q.PurgeMatching(ctx, func(uri string) bool { return site.Key(uri) == "blocked.test" }); err != nil {
				t.Fatal(err)
			}
			drainNativeProjection(t, ctx, q)
			after, err := receiver.Counts(ctx)
			if err != nil || after.Known != counts.Known || after.Visited != counts.Visited {
				t.Fatal("cold replay subtracted hot deletion twice", counts, after, err)
			}
		})
	}
}

func TestHotCleanupRejectsLatePolicyChangeBeforeSync(t *testing.T) {
	ctx := context.Background()
	q, receiver, policy := hotCleanupFixture(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	s := sources[0].Store
	var edges []report.URL
	var visited []string
	for _, host := range []string{"blocked.test", "newly-blocked.test", "keep.test"} {
		uri := "http://" + host + "/"
		edges = append(edges, report.URL{URI: uri})
		visited = append(visited, uri)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "mixed", AccountURLs: true, Edges: edges, Visited: visited}); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	var once sync.Once
	match := func(uri string) bool {
		once.Do(func() {
			if _, e := policy.Trigger("http://newly-blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
				t.Error(e)
			}
		})
		return site.Key(uri) == "blocked.test"
	}
	before := s.syncCommits.Load()
	backend := &SpinePageBackend{Store: s}
	_, _, _, err = backend.CleanupMetadata(ctx, 0, match, true)
	if !errors.Is(err, protection.ErrChanged) {
		t.Fatal("late policy did not reject prepared replacement", err)
	}
	if s.syncCommits.Load() != before || s.failure.Load() != nil {
		t.Fatal("rejected cleanup committed or poisoned owner")
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 3 || counts.Visited != 3 {
		t.Fatal("rejected cleanup changed receipts", counts, err)
	}
	_, _, _, err = backend.CleanupMetadata(ctx, 0, func(uri string) bool { return site.Key(uri) == "blocked.test" }, true)
	if err != nil {
		t.Fatal(err)
	}
	drainNativeProjection(t, ctx, q)
	after, err := receiver.Counts(ctx)
	if err != nil || after.Known != 1 || after.Visited != 1 {
		t.Fatal("unrelated records lost after fresh cleanup", after, err)
	}
}
