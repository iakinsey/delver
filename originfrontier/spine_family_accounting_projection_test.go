package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

// Reproduces the real application stream: native counter effects interleaved
// with family-owner and source-owner projections, all sharing durable cursors.
func TestNativeFamilyMetadataSharesAccountedReportStream(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, policy := ownerEventQueue(t, shards)
			receiver, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			receiver.SetProtection(policy)
			for i, store := range stores {
				host := ""
				for candidate := 0; candidate < 4096; candidate++ {
					name := fmt.Sprintf("integration-%d.test", candidate)
					if layout.Owner(name) == i {
						host = name
						break
					}
				}
				if host == "" {
					t.Fatal("fixture missed physical URL owner", i)
				}
				uri := "http://" + host + "/page"
				if _, err := store.CommitEffects(ctx, NativeEffects{Identity: "graph", AccountURLs: true, Edges: []report.URL{{URI: uri}}, Visited: []string{uri}}); err != nil {
					t.Fatal(err)
				}
			}
			profile := ownerEventProfile("integration.test", 0, 1)
			settings := repetition.Default()
			id := repetition.ProfileFamilyID(profile)
			if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "analysis", FamilyID: id, Profile: profile, Settings: settings}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: "analysis", FamilyID: id, Profile: profile, Settings: settings}); err != nil {
				t.Fatal(err)
			}
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			for pass := 0; pass < 3; pass++ {
				if _, err := ProjectReportSourcesPass(ctx, receiver, sources); err != nil {
					t.Fatal("family metadata blocked native report projection", err)
				}
			}
			counts, err := receiver.Counts(ctx)
			if err != nil || counts.Known != int64(shards) || counts.Visited != int64(shards) {
				t.Fatal("projection changed native counts", counts, err)
			}
			if revision, err := receiver.RepeatedRevision(ctx); err != nil || revision != 2 {
				t.Fatal("family/source metadata was lost or replayed", revision, err)
			}
			for _, source := range sources {
				position, err := receiver.ReportSourceCheckpoint(ctx, source.Source)
				if err != nil || uint64(position) != source.Store.view.Load().Next-1 {
					t.Fatal("source did not drain", position, err)
				}
			}
		})
	}
}
