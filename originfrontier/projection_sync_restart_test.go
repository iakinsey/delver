package originfrontier_test

import (
	"context"
	"errors"
	n "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"path/filepath"
	"testing"
)

func TestPendingProtectedReportAtSynchronousGraphStartup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	r, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	options := n.ReadyQueueOptions{Key: root, Strategy: n.BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: p, NativeURLAccounting: true, SynchronousGraph: true}
	q, e := n.OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 1)
	if e != nil {
		t.Fatal(e)
	}
	if e = q.BindReportProjection(r); e != nil {
		t.Fatal(e)
	}
	if e = r.CommitNativeRawEdges(ctx, []report.URL{{URI: "http://blocked.test/", Origin: "http://allowed.test/"}}); e != nil {
		t.Fatal(e)
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		t.Fatal(e)
	}
	_, e = sources[0].Store.CommitEffects(ctx, n.NativeEffects{Identity: "before-policy", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/"}, {URI: "http://allowed.test/"}}, Visited: []string{"http://allowed.test/"}})
	if e != nil {
		t.Fatal(e)
	}
	for n := 0; n < 6; n++ {
		debt, err := q.ProjectReports(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if debt == 0 {
			break
		}
	}
	// A later pending observation references an already projected URL.
	_, e = sources[0].Store.CommitEffects(ctx, n.NativeEffects{Identity: "pending-before-policy", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/", Origin: "http://allowed.test/"}, {URI: "http://allowed.test/"}}})
	if e != nil {
		t.Fatal(e)
	}
	_, e = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 1)
	if !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	if e = q.Close(); e != nil {
		t.Fatal(e)
	}
	q, e = n.OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 1)
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	if e = q.BindReportProjection(r); e != nil {
		t.Fatalf("restart cannot finish raw graph barrier: %v", e)
	}
	targets, _, _, e := r.IncomingSites(ctx, "http://blocked.test/", 1)
	if e != nil || len(targets) != 2 {
		t.Fatalf("restart deleted uncaptured propagation graph: targets=%v err=%v", targets, e)
	}
}
