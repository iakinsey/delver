package report

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSourceCheckpointsMatchIndividualReads(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "reports.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	names := []string{"batch/one", "batch/two", "batch/missing"}
	for i, name := range names[:2] {
		through := int64(i + 1)
		if _, err = s.ApplyReportSource(ctx, name, 0, through, nil); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.ReportSourceCheckpoints(ctx, names)
	if err != nil || len(all) != 3 {
		t.Fatal(all, err)
	}
	for _, name := range names {
		one, err := s.ReportSourceCheckpoint(ctx, name)
		if err != nil || all[name] != one {
			t.Fatal("batched cursor differs", name, all[name], one, err)
		}
	}
	for _, bad := range [][]string{nil, {"batch/one", "batch/one"}, {""}, make([]string, 9)} {
		if _, err = s.ReportSourceCheckpoints(ctx, bad); err == nil {
			t.Fatal("unbounded or invalid source accepted", bad)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.ReportSourceCheckpoints(cancelled, names); err == nil {
		t.Fatal("cancelled read succeeded")
	}
}
