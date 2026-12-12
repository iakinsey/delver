package report

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeProgressMetricsExcludeOverlappingReplay(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "reports.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	genuine := 0
	observer := func(name string, _ time.Duration) {
		if name == "frontier_projection_progress" {
			genuine++
		}
	}
	input := []SourceReportBatch{{Source: "progress/owner", After: 0, Through: 1, Updates: []SourceReport{{Sequence: 1, Edges: []URL{{URI: "http://progress.test/a"}}}}}}
	for i := 0; i < 2; i++ {
		if _, err = s.ApplyReportSourcesObserved(ctx, input, observer); err != nil {
			t.Fatal(err)
		}
	}
	if genuine != 1 {
		t.Fatal("replayed offer counted as genuine progress", genuine)
	}
	metrics := s.CommitPerformance()
	if metrics["report_native_progress_commit_attempts"] != 1 || metrics["report_coalesced_commit_attempts"] != 2 {
		t.Fatal("physical native-progress commits were diluted by replay", metrics)
	}
}
