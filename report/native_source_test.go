package report

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"path/filepath"
	"testing"
	"time"
)

func TestReportSourceCommitsRowsAndCheckpointTogether(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, e := Open(path, false)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	update := SourceReport{Sequence: 1, Edges: []URL{{URI: "http://target.test/a", Origin: "http://source.test/"}}, Visited: []string{"http://target.test/a"}, Record: &SavedRecord{Key: "attempt", URI: "http://target.test/a", Host: "target.test", Timestamp: 1, Outcome: "success", Status: 200, Title: "example"}}
	if n, e := s.ApplyReportSource(ctx, "native/owner", 0, 1, []SourceReport{update}); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	counts, e := s.Counts(ctx)
	if e != nil || counts.Known != 1 || counts.Visited != 1 || counts.Edges != 1 {
		t.Fatal(counts, e)
	}
	// Projection/checkpoint tuning must not relax transaction durability.
	var synchronous int
	if e = s.db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); e != nil || synchronous != 2 {
		t.Fatal("native report commits must remain FULL synchronous", synchronous, e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(path, false)
	if e != nil {
		t.Fatal(e)
	}
	if n, e := s.ReportSourceCheckpoint(ctx, "native/owner"); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if n, e := s.ApplyReportSource(ctx, "native/owner", 0, 1, []SourceReport{update}); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	records, e := s.Records(ctx, RecordQuery{Limit: 50})
	if e != nil || len(records) != 1 {
		t.Fatal(records, e)
	}
	// A failure after inserting an edge must roll back the edge and watermark.
	bad := SourceReport{Sequence: 2, Edges: []URL{{URI: "http://other.test/a"}}, Visited: []string{"not a valid URL"}}
	if _, e = s.ApplyReportSource(ctx, "native/owner", 1, 2, []SourceReport{bad}); e == nil {
		t.Fatal("invalid projection accepted")
	}
	if n, e := s.ReportSourceCheckpoint(ctx, "native/owner"); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	counts, e = s.Counts(ctx)
	if e != nil || counts.Known != 1 {
		t.Fatal("failed transaction leaked rows", counts, e)
	}
	if _, e = s.ApplyReportSource(ctx, "native/owner", 2, 3, nil); e == nil {
		t.Fatal("checkpoint gap accepted")
	}
	// Purged gaps can advance the durable prefix without inventing records.
	if n, e := s.ApplyReportSource(ctx, "native/owner", 1, 3, nil); e != nil || n != 3 {
		t.Fatal(n, e)
	}
}

func TestReportSourceProtectionAndCancellationCannotAdvanceWatermark(t *testing.T) {
	ctx := context.Background()
	policy, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	s.SetProtection(policy)
	if _, e = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	updates := []SourceReport{{Sequence: 1, Edges: []URL{{URI: "http://safe.test/a", Origin: "http://blocked.test/ref"}}}}
	if _, e = s.ApplyReportSource(ctx, "native/owner", 0, 1, updates); !errors.Is(e, protection.ErrChanged) {
		t.Fatal(e)
	}
	if n, e := s.ReportSourceCheckpoint(ctx, "native/owner"); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	counts, e := s.Counts(ctx)
	if e != nil || counts.Known != 0 {
		t.Fatal(counts, e)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, e = s.ApplyReportSource(cancelled, "native/owner", 0, 1, nil); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if n, e := s.ReportSourceCheckpoint(ctx, "native/owner"); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

func TestReportSourcesShareAtomicCommitAndRollback(t *testing.T) {
	ctx := context.Background()
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	batches := []SourceReportBatch{{Source: "owner/one", After: 0, Through: 1, Updates: []SourceReport{{Sequence: 1, Visited: []string{"http://one.test/"}}}}, {Source: "owner/two", After: 0, Through: 1, Updates: []SourceReport{{Sequence: 1, Visited: []string{"invalid URL"}}}}}
	if _, e = s.ApplyReportSources(ctx, batches); e == nil {
		t.Fatal("invalid second source accepted")
	}
	for _, batch := range batches {
		if n, e := s.ReportSourceCheckpoint(ctx, batch.Source); e != nil || n != 0 {
			t.Fatal("partial source commit", n, e)
		}
	}
	counts, e := s.Counts(ctx)
	if e != nil || counts.Known != 0 {
		t.Fatal("partial rows survived rollback", counts, e)
	}
	batches[1].Updates[0].Visited = []string{"http://two.test/"}
	applied, e := s.ApplyReportSources(ctx, batches)
	if e != nil || applied["owner/one"] != 1 || applied["owner/two"] != 1 {
		t.Fatal(applied, e)
	}
	counts, e = s.Counts(ctx)
	if e != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal(counts, e)
	}
}

func TestReportSourceDoesNotActivateRepeatedFamilyWriterFence(t *testing.T) {
	ctx := context.Background()
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.ApplyReportSource(ctx, "native/metadata", 0, 1, []SourceReport{{Sequence: 1, Visited: []string{"http://site.test/"}}}); e != nil {
		t.Fatal(e)
	}
	if e = s.RepeatedPages([]repetition.Update{sourceUpdate(1, "family", 1)}); e != nil {
		t.Fatal("metadata checkpoint disabled family projection", e)
	}
	if n, e := s.RepeatedSourceCheckpoint(ctx, "native/metadata"); e != nil || n != 0 {
		t.Fatal("different projection ledgers collided", n, e)
	}
}

func TestReportSourceFamiliesAndMetadataHaveOneAtomicBoundary(t *testing.T) {
	ctx := context.Background()
	s, e := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	family := sourceUpdate(900, "family", 3)
	update := SourceReport{Sequence: 1, Visited: []string{"http://fixture.test/"}, Repeated: []repetition.Update{family}}
	if _, e = s.db.Exec(`CREATE TRIGGER fail_family BEFORE INSERT ON repeated_families BEGIN SELECT RAISE(ABORT,'injected family failure'); END`); e != nil {
		t.Fatal(e)
	}
	if _, e = s.ApplyReportSource(ctx, "native/owner", 0, 1, []SourceReport{update}); e == nil {
		t.Fatal("family failure hidden")
	}
	counts, e := s.Counts(ctx)
	if e != nil || counts.Known != 0 {
		t.Fatal("metadata committed before family rows", counts, e)
	}
	if position, e := s.ReportSourceCheckpoint(ctx, "native/owner"); e != nil || position != 0 {
		t.Fatal(position, e)
	}
	if _, e = s.db.Exec(`DROP TRIGGER fail_family`); e != nil {
		t.Fatal(e)
	}
	if n, e := s.ApplyReportSource(ctx, "native/owner", 0, 1, []SourceReport{update}); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	var payload string
	if e = s.db.QueryRow(`SELECT payload FROM repeated_families WHERE id='family'`).Scan(&payload); e != nil {
		t.Fatal(e)
	}
	var stored repetition.Family
	if e = json.Unmarshal([]byte(payload), &stored); e != nil || !stored.Confirmed || stored.Sites != 3 {
		t.Fatal(stored, e)
	}
	var revision int64
	if e = s.db.QueryRow(`SELECT revision FROM repeated_meta WHERE id=1`).Scan(&revision); e != nil || revision != 1 {
		t.Fatal(revision, e)
	}
	if _, e = s.ApplyReportSource(ctx, "native/owner", 0, 1, []SourceReport{update}); e != nil {
		t.Fatal(e)
	}
	if e = s.db.QueryRow(`SELECT revision FROM repeated_meta WHERE id=1`).Scan(&revision); e != nil || revision != 1 {
		t.Fatal("replay advanced family revision", revision, e)
	}
	if e = s.RepeatedPages([]repetition.Update{sourceUpdate(901, "legacy", 3)}); e == nil {
		t.Fatal("native family projection failed to fence legacy revision writes")
	}
}

func TestReportSourcePhaseMeasurementsKeepTheSameDurableResult(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	phases := map[string]time.Duration{}
	before := time.Now()
	applied, err := s.ApplyReportSourcesObserved(ctx, []SourceReportBatch{{Source: "measured/owner", Through: 1, Updates: []SourceReport{{Sequence: 1, Visited: []string{"https://host.test/"}}}}}, func(name string, d time.Duration) { phases[name] += d })
	elapsed := time.Since(before)
	if err != nil || applied["measured/owner"] != 1 {
		t.Fatal(applied, err)
	}
	var total time.Duration
	for _, name := range []string{"frontier_projection_validate", "frontier_projection_policy_wait", "frontier_projection_writer_wait", "frontier_projection_statements", "frontier_projection_finish"} {
		if phases[name] <= 0 {
			t.Fatal("missing bounded phase", name, phases)
		}
		total += phases[name]
	}
	if total > elapsed {
		t.Fatal("phase timings exceed complete call", total, elapsed)
	}
	// Commit is a component of finish, not another disjoint phase.
	if phases["frontier_projection_commit"] <= 0 || phases["frontier_projection_commit"] > phases["frontier_projection_finish"] {
		t.Fatal("invalid commit component", phases)
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Visited != 1 {
		t.Fatal(counts, err)
	}
}
