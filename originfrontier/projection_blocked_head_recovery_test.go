package originfrontier

import (
	"context"
	"errors"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func TestProjectionClearsBlockedHeadWithoutWaitingForWorkspacePurge(t *testing.T) {
	ctx := context.Background()
	q, receiver, policy := hotCleanupFixture(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	s := sources[0].Store
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "before-block", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/"}, {URI: "http://allowed.test/", Origin: "http://blocked.test/"}}, Visited: []string{"http://blocked.test/", "http://allowed.test/"}, Record: &report.SavedRecord{Key: "allowed", URI: "http://allowed.test/", Host: "allowed.test", Status: 200, Outcome: "success"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	// Workspace cleanup can still be busy with a legacy resource. Projection
	// must make bounded, durable progress without invoking that full purge.
	var debt uint64 = 1
	for n := 0; n < 12 && debt > 0; n++ {
		debt, err = q.ProjectReports(ctx)
		if err != nil && !errors.Is(err, protection.ErrChanged) {
			t.Fatal(err)
		}
	}
	if debt != 0 || err != nil {
		t.Fatalf("blocked head still pins unrelated reports: debt=%d err=%v", debt, err)
	}
	rows, err := receiver.Records(ctx, report.RecordQuery{Limit: 50})
	if err != nil || len(rows) != 1 || rows[0].URI != "http://allowed.test/" {
		t.Fatal(rows, err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 || counts.Edges != 0 {
		t.Fatal(counts, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 1 || native.Visited != 1 {
		t.Fatal(native, err)
	}
	if !policy.HasUnfinished() {
		t.Fatal("projection must not claim workspace cleanup completed")
	}
}
