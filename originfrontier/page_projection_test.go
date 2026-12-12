package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/report"
)

func TestNativeProjectionResumesAfterLateBlockCleanup(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy, NativeURLAccounting: true}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	_, err = sources[0].Store.CommitEffects(ctx, NativeEffects{Identity: "mixed-before-block", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/"}, {URI: "http://keep.test/", Origin: "http://blocked.test/"}}, Visited: []string{"http://blocked.test/", "http://keep.test/"}, Record: &report.SavedRecord{Key: "keep", URI: "http://keep.test/", Host: "keep.test", Status: 200, Outcome: "success"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://blocked.test/", "synthetic-projection-policy", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	// A late block fences the receiver transaction. The bounded recovery
	// sanitizes its durable source prefix without waiting for global cleanup;
	// it must not acknowledge blocked rows or lose the allowed accounting.
	if debt, err := q.ProjectReports(ctx); err != nil || debt == 0 {
		t.Fatal("blocked projection did not enter bounded recovery", debt, err)
	}
	before, err := receiver.Counts(ctx)
	if err != nil || before.Known != 0 || before.Visited != 0 {
		t.Fatal("blocked prefix wrote report counts", before, err)
	}
	for pass := 0; pass < 20; pass++ {
		debt, err := q.ProjectReports(ctx)
		if err != nil {
			t.Fatalf("cleaned source pinned unrelated report projection: %v", err)
		}
		if debt == 0 {
			break
		}
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal("unrelated accounting did not drain", counts, err)
	}
	if err = q.PurgeMatching(ctx, func(uri string) bool { return site.Key(uri) == "blocked.test" }); err != nil {
		t.Fatal(err)
	}
	drainNativeProjection(t, ctx, q)
	after, err := receiver.Counts(ctx)
	if err != nil || after.Known != counts.Known || after.Visited != counts.Visited {
		t.Fatal("later workspace cleanup changed unrelated counts", after, err)
	}
	records, err := receiver.Records(ctx, report.RecordQuery{Limit: 50})
	if err != nil || len(records) != 1 || records[0].URI != "http://keep.test/" {
		t.Fatal("blocked report survived bounded recovery", records, err)
	}
}

func TestNativeProjectionActiveTimingExcludesEmptyPolls(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineCaptureQueue(ctx, root+"/spine", ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 4 << 20, ResidentHeads: true, Policy: policy}, []*Core{NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	q.controller.Store(c)
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err := q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 20; pass++ {
		if _, err := q.ProjectReports(ctx); err != nil {
			t.Fatal(err)
		}
	}
	key := "timing_frontier_report_projection_active_count"
	if count := c.Snapshot().Counters[key]; count != 0 {
		t.Fatal("empty passes entered active distribution", count)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sources[0].Store.CommitEffects(ctx, NativeEffects{Identity: "one-record", Record: &report.SavedRecord{URI: ownedTestURL(t, sources[0].Store), Key: "one-record", Outcome: "failed", Timestamp: 1}}); err != nil {
		t.Fatal(err)
	}
	drainNativeProjection(t, ctx, q)
	if count := c.Snapshot().Counters[key]; count != 1 {
		t.Fatal("nonempty pass was lost or diluted by later empty polls", count)
	}
}

func TestNativeQueueProjectionUsesStableManifestSources(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy}
	open := func() *PagedQueue {
		q, e := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore(), NewCore()})
		if e != nil {
			t.Fatal(e)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		t.Fatal(e)
	}
	for _, source := range sources {
		if _, e = source.Store.CommitEffects(ctx, NativeEffects{Identity: "input", Repeated: nil, Visited: nil, Edges: nil, Record: &report.SavedRecord{URI: ownedTestURL(t, source.Store), Key: source.Source + "/record", Outcome: "failed", Timestamp: 1}}); e != nil {
			t.Fatal(e)
		}
	}
	// The source URI is owned by each physical shard; its recorded attempt remains
	// available after queue shutdown/reopen and reporter reattachment.
	drainNativeProjection(t, ctx, q)

	for _, source := range sources {
		if at, e := receiver.ReportSourceCheckpoint(ctx, source.Source); e != nil || at == 0 {
			t.Fatal(at, e)
		}
	}
	if e = q.Close(); e != nil {
		t.Fatal(e)
	}
	q = open()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	next, e := q.NativeReportSources()
	if e != nil {
		t.Fatal(e)
	}
	for i := range next {
		if next[i].Source != sources[i].Source {
			t.Fatal("source identity changed on restart")
		}
	}
	if debt, e := q.ProjectReports(ctx); e != nil || debt != 0 {
		t.Fatal(debt, e)
	}
	records, e := receiver.Records(ctx, report.RecordQuery{Limit: 50})
	if e != nil || len(records) != 2 {
		t.Fatal(records, e)
	}
}

func ownedTestURL(t *testing.T, s *SpineStore) string {
	t.Helper()
	for i := 0; i < 8192; i++ {
		raw := fmt.Sprintf("http://owned-%d.test/", i)
		if s.buckets[readyBucket(site.Key(raw), 4096)] {
			return raw
		}
	}
	t.Fatal("no owned fixture site")
	return ""
}

func TestNativeProjectionSettlesRawGraphBeforePurgeDepthActivation(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 140; i++ {
		_, err = sources[0].Store.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprintf("prior-%d", i), Edges: []report.URL{{URI: fmt.Sprintf("http://target-%d.test/", i), Origin: "http://source.test/"}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	before, err := receiver.Counts(ctx)
	if err != nil || before.Edges != 0 {
		t.Fatal(before, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	options.SynchronousGraph = true
	q = open()
	defer q.Close()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err = q.BindReportProjectionContext(cancelled, receiver); err != context.Canceled {
		t.Fatal(err)
	}
	// A retry must finish the same durable input, including more than one pass.
	if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
		t.Fatal(err)
	}
	after, err := receiver.Counts(ctx)
	if err != nil || after.Edges != 140 {
		t.Fatal(after, err)
	}
	if debt, err := q.ProjectReports(ctx); err != nil || debt != 0 {
		t.Fatal(debt, err)
	}
}

// Projection acknowledges receiver commits synchronously; disposable physical
// retirement completes on the existing owner. Verify both eventually drain.
func drainNativeProjection(t *testing.T, ctx context.Context, q *PagedQueue) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		debt, err := q.ProjectReports(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if debt == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("projection and reclamation debt did not drain", debt)
		}
		time.Sleep(time.Millisecond)
	}
}
