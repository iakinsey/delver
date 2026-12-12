package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func TestNativeProjectionProgressesWhileAnotherShardScansColdHistory(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy, NativeURLAccounting: true}
	var q *PagedQueue
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	open := func() {
		q, err = OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 2)
		if err != nil {
			t.Fatal(err)
		}
		if err = q.BindReportProjection(receiver); err != nil {
			t.Fatal(err)
		}
	}
	open()
	defer func() {
		if q != nil {
			q.Close()
		}
	}()
	owned := func(prefix string, node int) string {
		for n := 0; n < 10000; n++ {
			uri := fmt.Sprintf("http://%s-%d.test/", prefix, n)
			if q.ownerIndex(site.Key(uri)) == node {
				return uri
			}
		}
		t.Fatal("no owned fixture location")
		return ""
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	cold := owned("cold", 0)
	for start := 0; start < 200; start += 128 {
		var edges []report.URL
		for i := start; i < min(start+128, 200); i++ {
			edges = append(edges, report.URL{URI: fmt.Sprintf("%spage/%d", cold, i)})
		}
		if _, err = sources[0].Store.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprintf("cold-%d", start), AccountURLs: true, Edges: edges}); err != nil {
			t.Fatal(err)
		}
	}
	drainNativeProjection(t, ctx, q)
	blocked, allowed := owned("blocked", 1), owned("allowed", 1)
	if _, err = sources[1].Store.CommitEffects(ctx, NativeEffects{Identity: "mixed-hot-prefix", AccountURLs: true, Edges: []report.URL{{URI: blocked}, {URI: allowed}}, Visited: []string{blocked, allowed}, Record: &report.SavedRecord{Key: "allowed-record", URI: allowed, Host: site.Key(allowed), Status: 200, Outcome: "success"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger(blocked, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	scan, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	unblock := func() { released.Do(func() { close(release) }) }
	defer unblock()
	physical, cancel := context.WithCancel(ctx)
	defer cancel()
	physical = protection.WithCleanupReporter(physical, func(n int64) {
		if n >= 64 {
			once.Do(func() { close(scan); <-release })
		}
	})
	match := func(uri string) bool { return site.Key(uri) == site.Key(blocked) }
	finished := make(chan error, 1)
	go func() { finished <- q.PurgeMatching(physical, match) }()
	select {
	case <-scan:
	case err := <-finished:
		t.Fatal("cold scan did not execute", err)
	case <-time.After(5 * time.Second):
		t.Fatal("cold scan never reached its bounded accounting pass")
	}
	// Physical receipt scanning is still active in shard zero. Shard one's
	// unrelated report must not wait for all that retained history to be read.
	for n := 0; n < 20; n++ {
		debt, err := q.ProjectReports(ctx)
		if err != nil {
			unblock()
			<-finished
			t.Fatalf("cold history pinned another shard's live reports: %v", err)
		}
		if debt == 0 {
			break
		}
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 201 || counts.Visited != 1 {
		unblock()
		<-finished
		t.Fatal("live projection counts diverged", counts, err)
	}
	// Interrupt after live cursor advancement, then reopen and retry physical
	// cleanup. Suppressed discoveries must never be subtracted as projected rows.
	cancel()
	unblock()
	if err = <-finished; !errors.Is(err, context.Canceled) {
		t.Fatal("fixture did not interrupt cold cleanup", err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	open()
	if err = q.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	drainNativeProjection(t, ctx, q)
	if err = q.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	after, err := receiver.Counts(ctx)
	if err != nil || after.Known != counts.Known || after.Visited != counts.Visited {
		t.Fatal("retry subtracted unprojected rows", counts, after, err)
	}
}
