package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"sort"
	"testing"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func receiptExportFixture(t *testing.T, shards int, sizes ...int) (*PagedQueue, *report.Store, []report.URLReceipt) {
	t.Helper()
	policy, root := pageQueueFixture(t)
	var cores []*Core
	for i := 0; i < shards; i++ {
		cores = append(cores, NewCore())
	}
	q, err := OpenSpineCaptureQueue(context.Background(), filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, Policy: policy}, cores)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		q.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); ledger.Close() })
	if err = q.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	var expected []report.URLReceipt
	count := 40
	if len(sizes) > 0 {
		count = sizes[0]
	}
	groups := make([]NativeEffects, shards)
	sequence := 0
	flush := func(node int) {
		t.Helper()
		input := groups[node]
		if len(input.Edges) == 0 {
			return
		}
		input.AccountURLs = true
		input.Identity = fmt.Sprintf("receipt-%d", sequence)
		sequence++
		if _, err := q.backends[node].(*SpinePageBackend).Store.CommitEffects(context.Background(), input); err != nil {
			t.Fatal(err)
		}
		groups[node] = NativeEffects{}
	}
	for i := 0; i < count; i++ {
		uri := fmt.Sprintf("http://receipt-site-%d.test/page/%d", i%257, i)
		_, host, err := report.Normalize(uri)
		if err != nil {
			t.Fatal(err)
		}
		node := q.ownerIndex(site.Key(uri))
		groups[node].Edges = append(groups[node].Edges, report.URL{URI: uri})
		visited := i%3 == 0
		if visited {
			groups[node].Visited = append(groups[node].Visited, uri)
		}
		expected = append(expected, report.URLReceipt{Key: sha256.Sum256([]byte(uri)), Host: host, Visited: visited})
		if len(groups[node].Edges) == 128 {
			flush(node)
		}
	}
	for node := range groups {
		flush(node)
	}
	for {
		debt, err := q.ProjectReports(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if debt == 0 {
			break
		}
	}
	sort.Slice(expected, func(i, j int) bool { return bytes.Compare(expected[i].Key[:], expected[j].Key[:]) < 0 })
	return q, ledger, expected
}

func TestShardedReceiptExportRestoresLegacyCountsAndOrderedDigest(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			q, ledger, expected := receiptExportFixture(t, shards, 2050)
			ctx := context.Background()
			reader, err := q.OpenURLReceiptSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			id := fmt.Sprintf("restore-%d", shards)
			if err = ledger.BeginLegacyURLReceiptRestore(ctx, id); err != nil {
				t.Fatal(err)
			}
			var got []report.URLReceipt
			for {
				rows, done, err := reader.Next(ctx, 3)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) > 3 {
					t.Fatal("unbounded export batch")
				}
				got = append(got, rows...)
				if err = ledger.AppendLegacyURLReceiptRestore(ctx, id, rows); err != nil {
					t.Fatal(err)
				}
				if done {
					break
				}
			}
			if len(got) != len(expected) {
				t.Fatal("receipt loss", len(got), len(expected))
			}
			h := sha256.New()
			var visited int64
			for i, row := range got {
				if row != expected[i] {
					t.Fatal("ordering, identity or visit state changed", i)
				}
				report.HashURLReceipt(h, row)
				if row.Visited {
					visited++
				}
			}
			var sum [32]byte
			copy(sum[:], h.Sum(nil))
			if err = ledger.FinishLegacyURLReceiptRestore(ctx, id, sum, int64(len(got)), visited); err != nil {
				t.Fatal(err)
			}
			counts, err := ledger.Counts(ctx)
			if err != nil || counts.Known != int64(len(got)) || counts.Visited != visited {
				t.Fatal("restored counts changed", counts, err)
			}
			active, err := ledger.NativeURLAccountingActive(ctx)
			if err != nil || active {
				t.Fatal("legacy accounting did not activate", active, err)
			}
		})
	}
}

func TestReceiptExportRejectsChangedSourceAndReleasesSnapshots(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 4)
	reader, err := q.OpenURLReceiptSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	uri := "http://after-snapshot.test/new"
	_, err = q.backends[q.ownerIndex(site.Key(uri))].(*SpinePageBackend).Store.CommitEffects(context.Background(), NativeEffects{Identity: "changed-source", AccountURLs: true, Edges: []report.URL{{URI: uri}}})
	if err != nil {
		t.Fatal(err)
	}
	if rows, _, err := reader.Next(context.Background(), 128); err == nil || len(rows) != 0 {
		t.Fatal("mixed URL generations exported", len(rows), err)
	}
	if err = reader.Close(); err != nil {
		t.Fatal(err)
	}
	// Opening and closing another snapshot, followed by fixture shutdown, must
	// not wait on a pin leaked by the rejected export.
	again, err := q.OpenURLReceiptSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = again.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptExportProtectionAndCancellationFences(t *testing.T) {
	for _, mode := range []string{"changed-policy", "blocked-source", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			q, _, _ := receiptExportFixture(t, 2)
			ctx := context.Background()
			var reader report.URLReceiptReader
			var err error
			if mode != "blocked-source" {
				reader, err = q.OpenURLReceiptSnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "canceled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			} else {
				if _, err = q.options.Policy.Trigger("http://receipt-site-0.test/page/0", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			}
			if mode == "blocked-source" {
				reader, err = q.OpenURLReceiptSnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
			}
			if rows, _, err := reader.Next(ctx, 128); err == nil || len(rows) != 0 {
				t.Fatal("unsafe receipt batch exported", len(rows), err)
			}
			if rows, _, err := reader.Next(context.Background(), 128); !errors.Is(err, ErrClosed) || len(rows) != 0 {
				t.Fatal("failed export retained an active snapshot", err)
			}
			if err = reader.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReceiptExportResumesAfterDeletedCursorAcrossShards(t *testing.T) {
	q, _, expected := receiptExportFixture(t, 4)
	ctx := context.Background()
	first, err := q.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prefix, _, err := first.Next(ctx, 13)
	if err != nil {
		t.Fatal(err)
	}
	cursor := prefix[len(prefix)-1].Key
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	// Remove the physical cursor using the existing owner-controlled cleanup.
	var victim string
	for i := 0; i < 40; i++ {
		uri := fmt.Sprintf("http://receipt-site-%d.test/page/%d", i%257, i)
		if sha256.Sum256([]byte(uri)) == cursor {
			victim = uri
			break
		}
	}
	if victim == "" {
		t.Fatal("cursor fixture missing")
	}
	if _, err = q.options.Policy.Trigger(victim, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	backend := q.backends[q.ownerIndex(site.Key(victim))].(*SpinePageBackend)
	var after uint64
	for {
		next, _, done, err := backend.CleanupURLAccounting(ctx, after, func(uri string) bool { return uri == victim }, true)
		if err != nil {
			t.Fatal(err)
		}
		after = next
		if done {
			break
		}
	}
	resume, err := q.OpenURLReceiptSnapshotAfter(ctx, cursor[:])
	if err != nil {
		t.Fatal(err)
	}
	defer resume.Close()
	var got []report.URLReceipt
	for {
		rows, done, err := resume.Next(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, rows...)
		if done {
			break
		}
	}
	want := expected[13:]
	if len(got) != len(want) {
		t.Fatal("deleted seek cursor lost or replayed receipts", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatal("resumed order changed", i)
		}
	}
}

func TestVisitedReceiptResolutionNeverTreatsKnownAsVisited(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 4, 2050)
	ctx := context.Background()
	reader, err := q.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	count := 0
	for {
		rows, done, err := reader.Next(ctx, 128)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) > 0 {
			resolved, err := q.ResolveVisitedReceipts(ctx, rows)
			if err != nil {
				t.Fatal(err)
			}
			wanted := map[[32]byte]bool{}
			for _, row := range rows {
				if row.Visited {
					wanted[row.Key] = true
				}
			}
			if len(resolved) != len(wanted) {
				t.Fatal("visited resolution lost or invented identities", len(resolved), len(wanted))
			}
			for _, uri := range resolved {
				if !wanted[sha256.Sum256([]byte(uri))] {
					t.Fatal("unvisited identity became a completed fact")
				}
			}
			count += len(resolved)
		}
		if done {
			break
		}
	}
	if count != 684 {
		t.Fatal("unexpected visited cohort", count)
	}
}

func TestVisitedReceiptResolutionKeepsUnknownHistoricalIdentitiesUnavailable(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, Policy: policy}, []*Core{NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	const uri = "http://legacy.test/visited"
	if err = ledger.Discover(ctx, []report.URL{{URI: uri}}); err != nil {
		t.Fatal(err)
	}
	if err = ledger.Response(ctx, uri, 200); err != nil {
		t.Fatal(err)
	}
	if err = q.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	row := report.URLReceipt{Key: sha256.Sum256([]byte(uri)), Host: "legacy.test", Visited: true}
	got, err := q.ResolveVisitedReceipts(ctx, []report.URLReceipt{row})
	if err != nil || len(got) != 0 {
		t.Fatal("legacy hash-only receipt invented a URL", got, err)
	}
	if _, err = q.backends[0].(*SpinePageBackend).Store.CommitEffects(ctx, NativeEffects{Identity: "hydrate", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	got, err = q.ResolveVisitedReceipts(ctx, []report.URLReceipt{row})
	if err != nil || len(got) != 1 || got[0] != uri {
		t.Fatal("newly retained identity did not resolve", got, err)
	}
}

func TestVisitedReceiptResolutionRejectsChangedBlockedAndCanceledInputs(t *testing.T) {
	q, _, rows := receiptExportFixture(t, 2)
	var visited, unvisited report.URLReceipt
	for _, row := range rows {
		if row.Visited {
			visited = row
		} else {
			unvisited = row
		}
	}
	unvisited.Visited = true
	if got, err := q.ResolveVisitedReceipts(context.Background(), []report.URLReceipt{unvisited}); err == nil || len(got) != 0 {
		t.Fatal("stale visited claim accepted", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := q.ResolveVisitedReceipts(ctx, []report.URLReceipt{visited}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := q.options.Policy.Trigger("http://"+visited.Host+"/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if got, err := q.ResolveVisitedReceipts(context.Background(), []report.URLReceipt{visited}); !errors.Is(err, protection.ErrBlocked) || len(got) != 0 {
		t.Fatal("blocked visited identity resolved", got, err)
	}
}

func TestSchedulingReceiptResolutionIncludesFailuresWithoutInventingVisits(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 4)
	ctx := context.Background()
	failed := "http://failed.test/page"
	novel := "http://novel.test/page"
	for _, uri := range []string{failed, novel} {
		node := q.ownerIndex(site.Key(uri))
		input := NativeEffects{Identity: fmt.Sprintf("scheduling-%x", sha256.Sum256([]byte(uri))), AccountURLs: true, Edges: []report.URL{{URI: uri}}}
		if uri == failed {
			input.Record = &report.SavedRecord{Key: "failed-attempt", URI: uri, Outcome: "failed"}
		}
		if _, err := q.backends[node].(*SpinePageBackend).Store.CommitEffects(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := q.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var selected []report.URLReceipt
	for {
		rows, done, e := reader.Next(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		for _, row := range rows {
			if row.Host == "failed.test" || row.Host == "novel.test" {
				if row.Visited {
					t.Fatal("failure or unfetched URL counted visited", row)
				}
				selected = append(selected, row)
			}
		}
		if done {
			break
		}
	}
	if len(selected) != 2 {
		t.Fatal(selected)
	}
	visited, err := q.ResolveVisitedReceipts(ctx, selected)
	if err != nil || len(visited) != 0 {
		t.Fatal("failed attempt invented a visited result", visited, err)
	}
	seen, err := q.ResolveSchedulingReceipts(ctx, selected)
	if err != nil || len(seen) != 1 || seen[0] != failed {
		t.Fatal("rollback lost failed dedup or suppressed unvisited discovery", seen, err)
	}
	if _, err = q.options.Policy.Trigger(failed, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if seen, err = q.ResolveSchedulingReceipts(ctx, selected); !errors.Is(err, protection.ErrBlocked) || len(seen) != 0 {
		t.Fatal("blocked history escaped reverse-projection protection", seen, err)
	}
}
