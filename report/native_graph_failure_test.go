package report

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestNativeGraphLaterFailureRollsBackSource(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var updates []SourceReport
	for event := 0; event < 4; event++ {
		u := SourceReport{Sequence: int64(event + 1)}
		for i := 0; i < 128; i++ {
			u.Edges = append(u.Edges, URL{URI: fmt.Sprintf("https://target%d.test/", event*128+i), Origin: "https://source.test/"})
		}
		updates = append(updates, u)
	}
	_, err = s.db.Exec(`CREATE TRIGGER fail_later_edge BEFORE INSERT ON edges WHEN (SELECT name FROM hosts WHERE id=NEW.target)='target300.test' BEGIN SELECT RAISE(ABORT,'controlled later edge failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ApplyReportSource(ctx, "grouped/failure", 0, 4, updates); err == nil {
		t.Fatal("expected later edge failure")
	}
	position, err := s.ReportSourceCheckpoint(ctx, "grouped/failure")
	if err != nil || position != 0 {
		t.Fatal("failed transaction advanced checkpoint", position, err)
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 0 || counts.Edges != 0 || counts.Hosts != 0 {
		t.Fatal("failed transaction retained graph rows or trigger counters", counts, err)
	}
	if _, err = s.db.Exec(`DROP TRIGGER fail_later_edge`); err != nil {
		t.Fatal(err)
	}
	for replay := 0; replay < 2; replay++ {
		if _, err = s.ApplyReportSource(ctx, "grouped/failure", 0, 4, updates); err != nil {
			t.Fatal(err)
		}
		counts, err = s.Counts(ctx)
		if err != nil || counts.Known != 512 || counts.Edges != 512 || counts.Hosts != 513 {
			t.Fatal("replay changed graph rows or trigger counters", counts, err)
		}
	}
}
