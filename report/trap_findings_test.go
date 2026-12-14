package report

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/trap"
	"path/filepath"
	"testing"
)

func TestTrapFindingsMultiplePatternsPaginationAndPurge(t *testing.T) {
	ctx := context.Background()
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for i := 0; i < 5; i++ {
		f := trap.Finding{Site: "example.test", Origin: "https://example.test", Pattern: fmt.Sprintf("/page/%d", i), Version: 1, Latest: 10, First: 1, Status: "suspected", Settings: trap.ExpandedDefault()}
		f.ID = trap.FindingID(f.Origin, f.Pattern)
		if e = s.ApplyTrapDecisions(ctx, []TrapUpdate{{Site: f.Site, Finding: &f}}); e != nil {
			t.Fatal(e)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	for {
		p, e := s.ReadTrapFindings(ctx, TrapQuery{Host: "example.test", After: cursor, Limit: 2})
		if e != nil {
			t.Fatal(e)
		}
		for _, f := range p.Rows {
			if seen[f.ID] {
				t.Fatal("duplicate page entry")
			}
			seen[f.ID] = true
			d, e := s.ReadTrapFinding(ctx, f.ID)
			if e != nil || d.ID != f.ID {
				t.Fatal(d, e)
			}
		}
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	if len(seen) != 5 {
		t.Fatal("site primary key lost findings", len(seen))
	}
	if e = s.purgeTrapDecisions(ctx, func(raw string) bool { return raw == "https://example.test" || raw == "http://example.test/" }); e != nil {
		t.Fatal(e)
	}
	p, e := s.ReadTrapFindings(ctx, TrapQuery{})
	if e != nil || len(p.Rows) != 0 {
		t.Fatal(p, e)
	}
}
func TestTrapFindingRejectsInvalidCursorAndBounds(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for _, q := range []TrapQuery{{Limit: 201}, {After: "invalid"}, {From: 10, To: 1}} {
		if _, e = s.ReadTrapFindings(context.Background(), q); e == nil {
			t.Fatal("invalid query accepted", q)
		}
	}
}

func TestLegacyFindingReportsMeasuredThresholdResults(t *testing.T) {
	d := trap.Decision{Site: "example.test", Samples: 20, Settings: trap.Default(), Similarity: 1, Novelty: 0, Redundancy: 1}
	for _, signal := range LegacyTrapFinding(d).Signals {
		if !signal.Met {
			t.Fatalf("matching legacy measurement reported as unmatched: %+v", signal)
		}
	}
	d.Similarity, d.Novelty, d.Redundancy = 0, 1, 0
	for _, signal := range LegacyTrapFinding(d).Signals {
		if signal.Met {
			t.Fatalf("nonmatching measurement reported as matched: %+v", signal)
		}
	}
}

func TestTrapFindingSurveyStateFiltersAndCounts(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for i, status := range []string{"sampling", "sample_complete", "budget_exhausted"} {
		f := trap.Finding{Site: "example.test", Origin: "https://example.test", Pattern: fmt.Sprintf("/page/%d", i), Version: 1, Latest: int64(i + 1), First: 1, Status: "suspected", Settings: trap.ExpandedDefault(), Survey: &trap.SurveySummary{Status: status}}
		f.ID = trap.FindingID(f.Origin, f.Pattern)
		if e = s.ApplyTrapDecisions(context.Background(), []TrapUpdate{{Site: f.Site, Finding: &f}}); e != nil {
			t.Fatal(e)
		}
	}
	for _, status := range []string{"sample_complete", "budget_exhausted"} {
		page, e := s.ReadTrapFindings(context.Background(), TrapQuery{Status: status})
		if e != nil || len(page.Rows) != 1 || page.Rows[0].Survey.Status != status || page.Counts[status] != 1 || page.Counts["suspected"] != 3 {
			t.Fatal(status, page, e)
		}
	}
}
