package report

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
)

func TestNativeRawGraphDurableIncomingEvidenceWithoutURLAccountingChanges(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "report.sqlite")
	s, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	s.SetProtection(policy)
	if err = s.CommitNativeRawEdges(ctx, []URL{{URI: "http://target.test/", Origin: "http://parent.test/"}}); err == nil {
		t.Fatal("raw graph accepted unprepared native accounting")
	}
	if _, err = s.ApplyReportSource(ctx, "native/setup", 0, 1, []SourceReport{{Sequence: 1, AccountURLs: true, Edges: []URL{{URI: "http://known.test/"}}, URLChanges: []URLTransition{{Index: 0, Known: true}}}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	edges := []URL{{URI: "http://parent.test/", Origin: "http://upstream.test/"}, {URI: "http://target.test/", Origin: "http://parent.test/"}, {URI: "http://outgoing.test/", Origin: "http://target.test/"}}
	for replay := 0; replay < 2; replay++ {
		if err = s.CommitNativeRawEdges(ctx, edges); err != nil {
			t.Fatal(err)
		}
	}
	after, err := s.Counts(ctx)
	if err != nil || after.Known != before.Known || after.Visited != before.Visited || after.Edges != 3 {
		t.Fatal("raw graph changed accounting or duplicated edges", before, after, err)
	}
	checkpoint, err := s.ReportSourceCheckpoint(ctx, "native/setup")
	if err != nil || checkpoint != 1 {
		t.Fatal("raw graph advanced projection cursor", checkpoint, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	s.SetProtection(policy)
	targets, _, _, err := s.IncomingSites(ctx, "http://target.test/", 2)
	if err != nil || len(targets) != 3 {
		t.Fatal("raw incoming graph did not survive restart", targets, err)
	}
	expected := map[string]int{"target.test": 0, "parent.test": 1, "upstream.test": 2}
	for _, target := range targets {
		distance, ok := expected[target.Site]
		if !ok || target.Distance != distance {
			t.Fatal("incoming propagation selected wrong site", target)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = s.CommitNativeRawEdges(canceled, edges); err == nil {
		t.Fatal("canceled raw graph accepted")
	}
	if err = s.CommitNativeRawEdges(ctx, make([]URL, 129)); err == nil {
		t.Fatal("unbounded graph accepted")
	}
	if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = s.CommitNativeRawEdges(ctx, []URL{{URI: "http://blocked.test/", Origin: "http://parent.test/"}}); err == nil {
		t.Fatal("blocked edge committed")
	}
	after, err = s.Counts(ctx)
	if err != nil || after.Edges != 3 {
		t.Fatal("blocked graph write left an edge", after, err)
	}
}
