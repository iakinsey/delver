package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

func TestSpineProjectionBoundedReceiverCheckpointAndRestart(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "spine")
	s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	receiver, e := report.Open(filepath.Join(root, "receiver.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	for i := 0; i < 129; i++ {
		uri := fmt.Sprintf("http://site.test/%d", i)
		if _, e = s.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprintf("input-%d", i), Edges: []report.URL{{URI: uri}}, Visited: []string{uri}}); e != nil {
			t.Fatal(e)
		}
	}
	updates, through, e := s.ReadReportSource(ctx, 0, 128)
	if e != nil || len(updates) != 128 || through != 128 {
		t.Fatal(len(updates), through, e)
	}
	n, debt, e := s.ProjectReportPass(ctx, receiver, "native/owner")
	if e != nil || n != 128 || debt != 1 {
		t.Fatal(n, debt, e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	n, debt, e = s.ProjectReportPass(ctx, receiver, "native/owner")
	if e != nil || n != 129 || debt != 0 {
		t.Fatal(n, debt, e)
	}
	counts, e := receiver.Counts(ctx)
	if e != nil || counts.Known != 129 || counts.Visited != 129 {
		t.Fatal(counts, e)
	}
	commits := s.writesCount.Load()
	if n, debt, e = s.ProjectReportPass(ctx, receiver, "native/owner"); e != nil || n != 129 || debt != 0 {
		t.Fatal(n, debt, e)
	}
	if commits != s.writesCount.Load() {
		t.Fatal("caught-up projection rewrote source")
	}
	if _, _, e = s.ReadReportSource(ctx, 130, 128); e == nil {
		t.Fatal("future source cursor accepted")
	}
}
