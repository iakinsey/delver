package report

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/repetition"
)

func TestAccountedGraphAcceptsInterleavedFamilyAndRecordMetadata(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	updates := []SourceReport{
		{Sequence: 1, Repeated: []repetition.Update{{Epoch: "synthetic-epoch", Hosts: []repetition.Host{{URI: "http://a.test/a", Host: "a.test", Site: "a.test", Samples: 1, Eligible: 1}}}}},
		{Sequence: 2, AccountURLs: true, Edges: []URL{{URI: "http://a.test/a"}}, URLChanges: []URLTransition{{Index: 0, Known: true}}},
		{Sequence: 3, Record: &SavedRecord{Key: "attempt", URI: "http://a.test/a", Host: "a.test", Timestamp: 1, Status: 200, Outcome: "success"}},
		{Sequence: 4, AccountURLs: true, Visited: []string{"http://a.test/a"}, URLChanges: []URLTransition{{Index: 0, Visited: true}}},
	}
	for replay := 0; replay < 2; replay++ {
		if n, err := s.ApplyReportSource(ctx, "source", 0, 4, updates); err != nil || n != 4 {
			t.Fatal("metadata interrupted native URL projection", n, err)
		}
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal("metadata changed URL accounting", counts, err)
	}
	records, err := s.Records(ctx, RecordQuery{Limit: 50})
	if err != nil || len(records) != 1 {
		t.Fatal("metadata projection lost or duplicated an attempt", len(records), err)
	}
	var receipts int
	if err := s.db.QueryRow(`SELECT count(*) FROM urls`).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatal("metadata reintroduced legacy URL receipts", receipts, err)
	}
	// Real legacy URL effects are still an incompatible accounting mode.
	bad := []SourceReport{{Sequence: 5, Edges: []URL{{URI: "http://a.test/b"}}}}
	if _, err := s.ApplyReportSource(ctx, "source", 4, 5, bad); err == nil {
		t.Fatal("legacy URL writes bypassed native accounting fence")
	}
	if n, err := s.ReportSourceCheckpoint(ctx, "source"); err != nil || n != 4 {
		t.Fatal("rejected URL write advanced checkpoint", n, err)
	}
}

func TestAccountedReportTransitionsKeepCountsWithoutSQLURLReceipts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u := SourceReport{Sequence: 1, AccountURLs: true, Edges: []URL{{URI: "http://a.test/a"}, {URI: "http://a.test/b"}}, Visited: []string{"http://a.test/a"}, URLChanges: []URLTransition{{Index: 0, Known: true}, {Index: 1, Known: true}, {Index: 2, Visited: true}}}
	if _, err = s.ApplyReportSource(ctx, "source", 0, 1, []SourceReport{u}); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 1 {
		t.Fatal(counts, err)
	}
	if _, err = s.ApplyReportSource(ctx, "source", 0, 1, []SourceReport{u}); err != nil {
		t.Fatal(err)
	}
	counts, err = s.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 1 {
		t.Fatal("replay", counts, err)
	}
	var n int
	if err = s.db.QueryRow(`SELECT count(*) FROM urls`).Scan(&n); err != nil || n != 0 {
		t.Fatal("duplicated durable URL receipts", n, err)
	}
	u.Sequence = 2
	u.Visited = []string{"http://a.test/b"}
	u.URLChanges = []URLTransition{{Index: 2, Visited: true}}
	if _, err = s.ApplyReportSource(ctx, "source", 1, 2, []SourceReport{u}); err != nil {
		t.Fatal(err)
	}
	counts, err = s.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal(counts, err)
	}
	hosts, err := s.Search(ctx, "a.test", "", 20)
	if err != nil || len(hosts) != 1 || hosts[0].Known != 2 || hosts[0].Visited != 2 {
		t.Fatal(hosts, err)
	}
}
func TestReportURLTransitionsRejectInvalidAndUnobservedEffects(t *testing.T) {
	base := SourceReport{AccountURLs: true, Edges: []URL{{URI: "http://a.test/a"}}, Visited: []string{"http://a.test/a"}}
	for _, change := range [][]URLTransition{{{Index: 2, Known: true}}, {{Index: 0}}, {{Index: 0, Known: true}, {Index: 1, Known: true}}, {{Index: 0, Visited: true}, {Index: 1, Visited: true}}} {
		u := base
		u.URLChanges = change
		if validateURLTransitions(u) == nil {
			t.Fatal("invalid transition accepted", change)
		}
	}
	u := base
	u.Visited = nil
	u.URLChanges = []URLTransition{{Index: 0, Visited: true}}
	if validateURLTransitions(u) == nil {
		t.Fatal("unobserved response accepted")
	}
	u = base
	u.AccountURLs = false
	u.URLChanges = []URLTransition{{Index: 0, Known: true}}
	if validateURLTransitions(u) == nil {
		t.Fatal("legacy stream accepted counters")
	}
}
func TestProtectionRebasesURLTransitionMarkers(t *testing.T) {
	before := SourceReport{AccountURLs: true, Edges: []URL{{URI: "http://blocked.test/a"}, {URI: "http://allowed.test/a"}}, Visited: []string{"http://blocked.test/a", "http://allowed.test/a"}, URLChanges: []URLTransition{{Index: 0, Known: true}, {Index: 1, Known: true}, {Index: 2, Visited: true}, {Index: 3, Visited: true}}}
	edges := before.Edges[1:]
	visited := before.Visited[1:]
	changes, err := RebaseURLTransitions(before, edges, visited)
	if err != nil || len(changes) != 1 || changes[0].Index != 0 || !changes[0].Known || !changes[0].Visited {
		t.Fatal(changes, err)
	}
	after := SourceReport{AccountURLs: true, Edges: edges, Visited: visited, URLChanges: changes}
	if err = validateURLTransitions(after); err != nil {
		t.Fatal(err)
	}
}

func TestAccountedSourceCannotSilentlyDoubleLegacyCounts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Discover(ctx, []URL{{URI: "http://a.test/a"}}); err != nil {
		t.Fatal(err)
	}
	u := SourceReport{Sequence: 1, AccountURLs: true, Edges: []URL{{URI: "http://a.test/a"}}, URLChanges: []URLTransition{{Index: 0, Known: true}}}
	if _, err = s.ApplyReportSource(ctx, "source", 0, 1, []SourceReport{u}); err == nil {
		t.Fatal("unmigrated legacy state accepted")
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 1 {
		t.Fatal(counts, err)
	}
}

func TestAccountedSourceFencesDirectLegacyWriters(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u := SourceReport{Sequence: 1, AccountURLs: true, Edges: []URL{{URI: "http://a.test/a"}}, URLChanges: []URLTransition{{Index: 0, Known: true}}}
	if _, err = s.ApplyReportSource(ctx, "source", 0, 1, []SourceReport{u}); err != nil {
		t.Fatal(err)
	}
	if err = s.Discover(ctx, []URL{{URI: "http://a.test/b"}}); err == nil {
		t.Fatal("legacy discovery bypassed owner")
	}
	if err = s.Response(ctx, "http://a.test/a", 200); err == nil {
		t.Fatal("legacy response bypassed owner")
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
}

func TestFailedRecordKnownTransitionDoesNotCountAsVisited(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	record := &SavedRecord{Key: "failed-attempt", URI: "http://failed.test/page", Host: "failed.test", Timestamp: 1, Outcome: "failed", Error: "synthetic timeout"}
	u := SourceReport{Sequence: 1, AccountURLs: true, Record: record, URLChanges: []URLTransition{{Index: 0, Known: true}}}
	for n := 0; n < 2; n++ {
		if _, err = s.ApplyReportSource(ctx, "failed", 0, 1, []SourceReport{u}); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 0 || counts.Edges != 0 {
		t.Fatal("failed metadata changed visited/graph semantics", counts, err)
	}
	rows, err := s.Records(ctx, RecordQuery{Limit: 50})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	// Removing an earlier discovery shifts the record slot while retaining the
	// known marker. Removing the record must remove its accounting marker too.
	before := SourceReport{AccountURLs: true, Edges: []URL{{URI: "http://other.test/"}}, Record: record, URLChanges: []URLTransition{{Index: 1, Known: true}}}
	changes, err := RebaseURLTransitions(before, nil, nil, record)
	if err != nil || len(changes) != 1 || changes[0].Index != 0 || !changes[0].Known || changes[0].Visited {
		t.Fatal(changes, err)
	}
	changes, err = RebaseURLTransitions(before, nil, nil, nil)
	if err != nil || len(changes) != 0 {
		t.Fatal("purged record retained transition", changes, err)
	}
	invalid := u
	invalid.URLChanges = []URLTransition{{Index: 0, Visited: true}}
	if err = validateURLTransitions(invalid); err == nil {
		t.Fatal("failed record fabricated a visit")
	}
}
