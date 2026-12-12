package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

func TestStoredRepeatedReplayDoesNotPublishDiscoveriesAndTracksDebt(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := repetition.Default()
	q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, []*Core{NewCore(), NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err := q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < 3; i++ {
			analysis := repeatedAnalysisFixture(t, fmt.Sprintf("history-%d.test", i), int64(i+1), settings)
			if err := q.AnalyzeStoredRepeated(ctx, fmt.Sprintf("record-%d", i), analysis, nil); err != nil {
				t.Fatal(err)
			}
		}
		sources, err := q.NativeReportSources()
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range sources {
			pending, _, _, _ := source.Store.Counts()
			if pending != 0 {
				t.Fatal("historical analysis republished fetch work", pending)
			}
		}
		complete := false
		for turn := 0; turn < 100; turn++ {
			complete, err = q.MaintainStoredRepeated(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if complete {
				break
			}
		}
		if !complete {
			t.Fatal("historical maintenance did not drain")
		}
		families, err := q.RepeatedPages(ctx, "", "", 50)
		if err != nil || len(families.Families) != 1 || !families.Families[0].Confirmed || families.Families[0].Observations != 3 {
			t.Fatal("historical replay changed coverage", families, err)
		}
	}
	if _, err := policy.Trigger("https://history-0.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	analysis := repeatedAnalysisFixture(t, "history-0.test", 100, settings)
	if err := q.AnalyzeStoredRepeated(ctx, "blocked-late-history", analysis, nil); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("historical analysis bypassed current policy", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := q.MaintainStoredRepeated(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal("historical maintenance ignored cancellation", err)
	}
}
