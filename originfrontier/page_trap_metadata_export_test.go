package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandedTrapMetadataReverseProjectionAndReimport(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := trap.Default()
			settings.Expanded = trap.ExpandedDefault()
			q, e := OpenSpineQueue(ctx, filepath.Join(root, "source"), ReadyQueueOptions{Key: root, Strategy: TrapSurvey, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Traps: &settings}, shards)
			if e != nil {
				t.Fatal(e)
			}
			defer q.Close()
			sources, e := q.NativeReportSources()
			if e != nil {
				t.Fatal(e)
			}
			canonical := "source.test"
			store := sources[q.ownerIndex(canonical)].Store
			p, e := trap.BuildPageEvidence("https://source.test/page/1", "", trap.Digest("harmless document"), trap.HashVector{1, 2, 3}, nil, true)
			if e != nil {
				t.Fatal(e)
			}
			f, e := store.observePattern(ctx, "observation", 1, p, settings)
			if e != nil {
				t.Fatal(e)
			}
			if e = store.SetTrapPatternExempt(ctx, canonical, f.ID, true); e != nil {
				t.Fatal(e)
			}
			w := Work{URL: p.URI, Origin: f.Origin, Site: canonical, RequestID: "reserved-probe"}
			if ok, e := store.reserveSiteSurvey(ctx, w, f, settings.Survey.Effective()); e != nil || !ok {
				t.Fatal(ok, e)
			}
			reader, e := q.OpenEvidenceRestoreSnapshot(ctx, "")
			if e != nil {
				t.Fatal(e)
			}
			rows := []frontier.ReplayDetectorRecord{}
			for {
				page, e := reader.NextPage(ctx, 2)
				if e != nil {
					reader.Close()
					t.Fatal(e)
				}
				rows = append(rows, page.Rows...)
				if page.Done {
					break
				}
			}
			reader.Close()
			foundFinding, foundBudget, foundDelivery, foundReceipt := false, false, false, false
			for _, row := range rows {
				if row.Key == "trap/pattern/"+canonical+"/"+f.ID {
					var got trap.Finding
					if e = json.Unmarshal(row.Value, &got); e != nil || !got.Exempt {
						t.Fatal("exemption lost", e)
					}
					foundFinding = true
				}
				if row.Key == "trap/survey/"+surveySettingsEpoch(&settings)+"/site/"+canonical {
					foundBudget = true
				}
				if strings.HasPrefix(row.Key, "trap/survey-delivery/") {
					foundDelivery = true
				}
				if strings.HasPrefix(row.Key, "native/trap-owner-receipt/pattern/") {
					foundReceipt = true
				}
			}
			if !foundFinding || !foundBudget || !foundDelivery || !foundReceipt {
				t.Fatal("incomplete detector projection", foundFinding, foundBudget, foundDelivery, foundReceipt)
			}
			// Exercise the actual legacy destination and its migration reader,
			// rather than only feeding native export rows directly back to native.
			legacy, e := frontier.OpenMigrationDestination(frontier.StoreParams{Path: filepath.Join(root, "legacy")})
			if e != nil {
				t.Fatal(e)
			}
			legacy.SetProtection(policy)
			if e = legacy.RestoreNativeEvidence(ctx, "roundtrip", "metadata", rows); e != nil {
				legacy.Close()
				t.Fatal(e)
			}
			rows = nil
			cursor := ""
			currentPolicy := policy.RecoveryPolicy()
			matcher := protection.NewMatcher(currentPolicy.Entries, currentPolicy.Targets)
			blocked := func(raw string) bool {
				return matcher.Matches(raw) || matcher.MatchesDomain(raw)
			}
			for {
				page, e := legacy.ReadDetectorMigrationPage(ctx, cursor, 2, blocked, func(row frontier.ReplayDetectorRecord) error {
					if len(row.Value) == 0 {
						return fmt.Errorf("unexpected invalidation of unblocked metadata %s", row.Key)
					}
					rows = append(rows, row)
					return nil
				})
				if e != nil {
					legacy.Close()
					t.Fatal(e)
				}
				if page.Complete {
					break
				}
				cursor = page.After
			}
			if e = legacy.Close(); e != nil {
				t.Fatal(e)
			}
			destination, e := OpenSpineQueue(ctx, filepath.Join(root, "target"), ReadyQueueOptions{Key: root + "-target", Strategy: TrapSurvey, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Traps: &settings}, shards)
			if e != nil {
				t.Fatal(e)
			}
			defer destination.Close()
			for _, row := range rows {
				for replay := 0; replay < 2; replay++ {
					if e = destination.ImportLegacyDetectorRecord(ctx, "roundtrip", row); e != nil {
						t.Fatal(row.Key, e)
					}
				}
			}
			targetSources, _ := destination.NativeReportSources()
			target := targetSources[destination.ownerIndex(canonical)].Store
			v, e := target.acquireSpineView(true)
			if e != nil {
				t.Fatal(e)
			}
			defer v.reader.release()
			state, e := readSurveyScope(target, v, surveyKey(surveySettingsEpoch(&settings), "site", canonical))
			if e != nil || state.Budget.Used != 1 {
				t.Fatal("probe credit changed during replay", state, e)
			}
		})
	}
}
