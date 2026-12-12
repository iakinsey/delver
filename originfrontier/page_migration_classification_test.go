package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

func TestImportedClassificationsRestoreOnlyInvalidatedRepeatedWork(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := repetition.Default()
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 32, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy, RepeatedPages: &settings}, 2)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			p := ownerEventProfile("valid-source.test", 0, 1)
			family := repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(p), Epoch: repetition.SettingsEpoch(settings), Confirmed: true, Sites: 3}, Prototype: p}
			familyRaw, _ := json.Marshal(family)
			valid := repetition.SiteState{Host: repetition.Host{Host: "valid-source.test", Site: "valid-source.test", URI: "https://valid-source.test/page", Epoch: family.Epoch, Family: family.ID}, Window: []repetition.Observation{{URI: "https://valid-source.test/page", Family: family.ID, Eligible: true}}}
			empty := repetition.SiteState{Host: repetition.Host{Site: "invalidated-source.test", Epoch: family.Epoch}}
			for _, state := range []repetition.SiteState{valid, empty} {
				raw, _ := json.Marshal(state)
				if err := q.ImportLegacyDetectorRecord(ctx, "migration", frontier.ReplayDetectorRecord{Key: "repeated/site/" + state.Site, Value: raw}); err != nil {
					t.Fatal(err)
				}
			}
			if err := q.ImportLegacyDetectorRecord(ctx, "migration", frontier.ReplayDetectorRecord{Key: "repeated/family/" + family.ID, Value: familyRaw}); err != nil {
				t.Fatal(err)
			}
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			node := q.options.Layout.Owner("destination.test")
			work := make([]Work, 4)
			for n, source := range []string{"invalidated-source.test", "invalidated-source.test", "valid-source.test", "unknown-source.test"} {
				work[n] = Work{URL: fmt.Sprintf("https://destination.test/%d", n), Origin: "https://destination.test", Site: "destination.test", Source: "https://" + source + "/page", Depth: n + 2, Hops: 2, QueueAttempts: 1, Repeated: n != 1}
			}
			pages, err := sources[node].Store.Append(ctx, "pending", work)
			if err != nil || len(pages) != 1 {
				t.Fatal(err)
			}
			for replay := 0; replay < 2; replay++ {
				cursor, changes, complete := int64(0), 0, false
				for turn := 0; turn < 10; turn++ {
					next, scanned, changed, done, err := q.ReconcileImportedClassificationsPage(ctx, cursor)
					if err != nil || scanned > 128 {
						t.Fatal(scanned, err)
					}
					cursor, changes, complete = next, changes+changed, done
					if done {
						break
					}
				}
				if !complete || changes != map[int]int{0: 1, 1: 0}[replay] {
					t.Fatal("classification migration lost progress or rewrote replay", complete, changes)
				}
			}
			frame, err := sources[node].Store.Frame(ctx, pages[0].Sequence)
			if err != nil || len(frame.Work) != len(work) {
				t.Fatal(err)
			}
			work[0].Repeated, work[0].RepeatedExempt = false, true
			for n := range work {
				if !reflect.DeepEqual(frame.Work[n], work[n]) {
					t.Fatalf("classification changed unrelated provenance or request metadata: index=%d got=%+v expected=%+v", n, frame.Work[n], work[n])
				}
			}
		})
	}
}
