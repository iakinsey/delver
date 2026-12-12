package originfrontier

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

func TestFamilyOverrideReclassifiesPendingWorkByExactSourceAndRestores(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) { testFamilyOverridePendingClasses(t, strategy) })
	}
}

func testFamilyOverridePendingClasses(t *testing.T, strategy Strategy) {
	t.Helper()
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := repetition.Default()
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, 2)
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
	var family string
	for i, host := range []string{"one.test", "two.test", "three.test"} {
		analysis := repeatedAnalysisFixture(t, host, int64(i+1), settings)
		decision, err := q.ObserveRepeatedAnalysis(ctx, fmt.Sprint(i), analysis, nil, settings)
		if err != nil {
			t.Fatal(err)
		}
		family = decision.FamilyID
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	node := q.options.Layout.Owner("destination.test")
	work := make([]Work, 4)
	for i, source := range []string{"https://one.test/page", "https://one.test/page", "https://child.one.test/page", "https://unrelated.test/page"} {
		work[i] = Work{URL: fmt.Sprintf("https://destination.test/%d", i), Origin: "https://destination.test", Site: "destination.test", Source: source, Depth: i + 1, Hops: 2, Repeated: i != 0}
	}
	pages, err := sources[node].Store.Append(ctx, "pending-class-fixture", work)
	if err != nil || len(pages) != 1 {
		t.Fatal(err)
	}
	for _, exempt := range []bool{true, false, true} {
		if err := q.SetFamilyExempt(ctx, family, exempt); err != nil {
			t.Fatal(err)
		}
		cursor, complete, changed := int64(0), false, 0
		for turn := 0; turn < 20; turn++ {
			next, scanned, n, done, err := q.ReclassifyRepeatedFamilyPage(ctx, family, exempt, cursor)
			if err != nil || scanned > 128 {
				t.Fatal("bounded family routing failed", err, scanned)
			}
			cursor, complete, changed = next, done, changed+n
			if complete {
				break
			}
		}
		if !complete || changed != 1 {
			t.Fatal("routing did not affect exactly its repeated source", complete, changed)
		}
		frame, err := sources[node].Store.Frame(ctx, pages[0].Sequence)
		if err != nil || len(frame.Work) != 4 {
			t.Fatal(err)
		}
		for i, got := range frame.Work {
			want := work[i]
			if i == 1 {
				want.Repeated, want.RepeatedExempt = !exempt, exempt
			}
			if got != want {
				t.Fatal("override changed unrelated or independent work", i, got, want)
			}
		}
		pending, completed, _, _ := sources[node].Store.Counts()
		if pending != 4 || completed != 0 {
			t.Fatal("override changed delivery counts", pending, completed)
		}
		// Ordinary maintenance must continue while a family is exempt and
		// after re-enabling schedules a fresh reconciliation generation.
		drained := false
		for turn := 0; turn < 100; turn++ {
			drained, err = q.MaintainStoredRepeated(ctx)
			if err != nil {
				t.Fatal("family override broke ordinary maintenance", err)
			}
			if drained {
				break
			}
		}
		if !drained {
			t.Fatal("override reconciliation did not drain")
		}
	}
}

func TestOldEpochFamilyOverrideCompletesAndPreservesCurrentEpoch(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := repetition.Default()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	open := func() *PagedQueue {
		q, e := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, 2)
		if e != nil {
			t.Fatal(e)
		}
		if e = q.BindReportProjection(receiver); e != nil {
			q.Close()
			t.Fatal(e)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	var family string
	for n, host := range []string{"one.test", "two.test", "three.test"} {
		d, e := q.ObserveRepeatedAnalysis(ctx, fmt.Sprint(n), repeatedAnalysisFixture(t, host, int64(n+1), settings), nil, settings)
		if e != nil {
			t.Fatal(e)
		}
		family = d.FamilyID
	}
	for {
		debt, e := q.ProjectReports(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if debt == 0 {
			break
		}
	}
	if e = q.Close(); e != nil {
		t.Fatal(e)
	}
	settings.TextSimilarity = .9
	q = open()
	for _, exempt := range []bool{true, false} {
		if e = q.SetFamilyExempt(ctx, family, exempt); e != nil {
			t.Fatal(e)
		}
		_, _, _, done, e := q.ReclassifyRepeatedFamilyPage(ctx, family, exempt, 0)
		if e != nil || !done {
			t.Fatal("old-epoch override failed", done, e)
		}
		for {
			debt, e := q.ProjectReports(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if debt == 0 {
				break
			}
		}
		check, e := sql.Open("sqlite3", "file:"+filepath.Join(root, "report.sqlite")+"?mode=ro")
		if e != nil {
			t.Fatal(e)
		}
		var activeEpoch string
		e = check.QueryRowContext(ctx, "SELECT epoch FROM repeated_meta WHERE id=1").Scan(&activeEpoch)
		check.Close()
		if e != nil || activeEpoch != repetition.SettingsEpoch(settings) {
			t.Fatal("override restored obsolete report settings", activeEpoch, e)
		}
		actual, e := q.inspectRepeatedFamily(ctx, family)
		if e != nil || actual.Exempt != exempt || actual.Epoch == repetition.SettingsEpoch(settings) {
			t.Fatal("override rewrote historical measurements", actual, e)
		}
		for step := 0; step < 20; step++ {
			worked, e := q.ProcessRepeatedMaintenance(ctx)
			if e != nil {
				t.Fatal("old-epoch maintenance failed", e)
			}
			if !worked {
				break
			}
		}
	}
}
