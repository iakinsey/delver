package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

func TestEvidenceReverseExportIncludesLiveFamiliesAndResumesAcrossShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := repetition.Default()
			q, e := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, shards)
			if e != nil {
				t.Fatal(e)
			}
			defer q.Close()
			ledger, e := report.Open(filepath.Join(root, "report.sqlite"), false)
			if e != nil {
				t.Fatal(e)
			}
			defer ledger.Close()
			if e = q.BindReportProjection(ledger); e != nil {
				t.Fatal(e)
			}
			var familyID string
			for n, host := range []string{"one.test", "two.test", "three.test"} {
				decision, e := q.ObserveRepeatedAnalysis(ctx, fmt.Sprint(n), repeatedAnalysisFixture(t, host, int64(n+1), settings), nil, settings)
				if e != nil {
					t.Fatal(e)
				}
				familyID = decision.FamilyID
			}
			want, e := q.inspectRepeatedFamily(ctx, familyID)
			if e != nil {
				t.Fatal(e)
			}
			cursor := ""
			seen := map[string]frontier.ReplayDetectorRecord{}
			for turn := 0; ; turn++ {
				reader, e := q.OpenEvidenceRestoreSnapshot(ctx, cursor)
				if e != nil {
					t.Fatal(e)
				}
				page, e := reader.NextPage(ctx, 1)
				reader.Close()
				if e != nil {
					t.Fatal(e)
				}
				if page.Scanned > 1 {
					t.Fatal("unbounded page")
				}
				for _, row := range page.Rows {
					if _, duplicate := seen[row.Key]; duplicate {
						t.Fatal("repeated exported key", row.Key)
					}
					seen[row.Key] = row
				}
				cursor = page.Cursor
				if page.Done {
					break
				}
				if turn > 200 {
					t.Fatal("export did not finish")
				}
			}
			var actual repetition.FamilyState
			if e = json.Unmarshal(seen["repeated/family/"+familyID].Value, &actual); e != nil || !reflect.DeepEqual(want, actual) {
				t.Fatal("live family changed", e)
			}
			for _, host := range []string{"one.test", "two.test", "three.test"} {
				if _, ok := seen["repeated/site/"+host]; !ok {
					t.Fatal("lost site window", host)
				}
				if row, ok := seen["repeated/member/"+familyID+"/"+host]; !ok || string(row.Value) != "1" {
					t.Fatal("lost legacy-readable membership", host)
				}
			}
			params := frontier.StoreParams{Path: filepath.Join(root, "legacy"), RepeatedPages: &settings}
			legacy, e := frontier.OpenStore(params)
			if e != nil {
				t.Fatal(e)
			}
			legacy.Close()
			source, e := frontier.OpenMigrationSource(params)
			if e != nil {
				t.Fatal(e)
			}
			defer source.Close()
			source.SetProtection(policy)
			interrupted := errors.New("checkpoint interrupted after durable evidence commit")
			if e = q.RestoreLegacyEvidence(ctx, "reverse", source, "", func(string, int64) error { return interrupted }); !errors.Is(e, interrupted) {
				t.Fatal(e)
			}
			var count int64
			if e = q.RestoreLegacyEvidence(ctx, "reverse", source, "", func(_ string, n int64) error { count += n; return nil }); e != nil {
				t.Fatal(e)
			}
			if count != int64(len(seen)) {
				t.Fatal("evidence replay lost rows", count, len(seen))
			}
			page, e := source.ReadDetectorMigrationPage(ctx, "", 128, func(string) bool { return false }, func(row frontier.ReplayDetectorRecord) error {
				if row.Key == "repeated/family/"+familyID {
					var restored repetition.FamilyState
					if e := json.Unmarshal(row.Value, &restored); e != nil {
						return e
					}
					// Restore rebuilds only the legacy lookup bucket; the family
					// measurements and retained observations remain authoritative.
					restored.Bucket = actual.Bucket
					if !reflect.DeepEqual(restored, actual) {
						return errors.New("reverse projection changed detector state")
					}
				}
				return nil
			})
			if e != nil || !page.Complete {
				t.Fatal(page.Complete, e)
			}
			// A policy change invalidates a previously pinned export, rather
			// than allowing delayed administrative writes to recreate a block.
			reader, e := q.OpenEvidenceRestoreSnapshot(ctx, "")
			if e != nil {
				t.Fatal(e)
			}
			defer reader.Close()
			_, e = policy.Trigger("https://one.test/", "synthetic", "crawl", "run", 0)
			if !errors.Is(e, protection.ErrBlocked) {
				t.Fatal(e)
			}
			if _, e = reader.NextPage(ctx, 128); e == nil {
				t.Fatal("export ignored changed protection")
			}
		})
	}
}
