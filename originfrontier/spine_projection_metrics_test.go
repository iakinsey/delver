package originfrontier

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

func TestSpineProjectionDistinguishesMetadataFromCursorOnlyOffers(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "owner"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	sources := []SpineReportSource{{Store: s, Source: "native/metrics"}}
	project := func() {
		t.Helper()
		if _, err := ProjectReportSourcesPass(ctx, receiver, sources); err != nil {
			t.Fatal(err)
		}
	}
	// Plain scheduling pages advance the sequence without publishing a report.
	if _, err = s.AppendUniform(ctx, "schedule", []Work{{URL: "http://queued.test/", Origin: "http://queued.test", Site: "queued.test"}}); err != nil {
		t.Fatal(err)
	}
	if receiver, _ := s.reportProjectionLag(); receiver == 0 {
		t.Fatal("unobserved source prefix missing from lag")
	}
	project()
	if receiver, retirement := s.reportProjectionLag(); receiver != 0 || retirement == 0 {
		t.Fatal("receiver progress and physical retirement were conflated", receiver, retirement)
	}
	project() // Only the already acknowledged prefix needs retirement.
	if receiver, retirement := s.reportProjectionLag(); receiver != 0 || retirement != 0 {
		t.Fatal("completed projection still reports debt", receiver, retirement)
	}
	m := s.WriteMetrics()
	if m["projection_receiver_calls"] != 1 || m["projection_cursor_only_calls"] != 1 || m["projection_offered_events"] != 0 || m["projection_offered_rows"] != 0 {
		t.Fatal("cursor advancement was counted as metadata", m)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "metadata", Edges: []report.URL{{URI: "http://a.test/"}, {URI: "http://b.test/"}}, Visited: []string{"http://visited.test/"}}); err != nil {
		t.Fatal(err)
	}
	project()
	project()
	// A stale observation must not make a durable receiving watermark regress.
	position := s.projectionReceivedSequence.Load()
	advanceReportPosition(&s.projectionReceivedSequence, position-1)
	if receiver, retirement := s.reportProjectionLag(); receiver != 0 || retirement != 0 {
		t.Fatal("stale checkpoint recreated lag", receiver, retirement)
	}
	m = s.WriteMetrics()
	if m["projection_receiver_calls"] != 2 || m["projection_cursor_only_calls"] != 1 || m["projection_offered_events"] != 1 || m["projection_offered_rows"] != 3 {
		t.Fatal("metadata offer or retirement was counted incorrectly", m)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 3 || counts.Visited != 1 {
		t.Fatal("projection accounting changed the receiver", counts, err)
	}
}
