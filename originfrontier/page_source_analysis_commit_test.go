package originfrontier

import (
	"context"
	"errors"
	"fmt"
	codec "github.com/iakinsey/delver/frontiercodec"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func TestCombinedSourceAnalysisCommitsClassificationAndPublicationOnce(t *testing.T) {
	for _, fault := range []string{"none", "before-sync", "after-sync"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			q, stores := parallelRoutingQueue(t)
			settings := repetition.Default()
			for i := 0; i < 2; i++ {
				analysis := repeatedAnalysisFixture(t, fmt.Sprintf("prior-%d.test", i), int64(i+1), settings)
				if _, err := q.ObserveRepeatedAnalysis(ctx, fmt.Sprint(i), analysis, nil, settings); err != nil {
					t.Fatal(err)
				}
			}
			host := routingSiteForOwner(t, q, 0)
			analysis := repeatedAnalysisFixture(t, host, 3, settings)
			_, event, err := q.prepareRepeatedAnalysis(ctx, "combined", analysis, nil, settings)
			if err != nil || event == nil || !event.AdmissionRepeated {
				t.Fatal("confirmed family input missing", event, err)
			}
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			source := q.ownerIndex(site.Key(analysis.URI))
			groups := make([]nativeAnalysisGroup, len(sources))
			record := report.RecordFromAnalysis("combined", analysis)
			groups[source].record = &record
			groups[source].visited = []string{analysis.URI}
			uri := "https://" + host + "/child"
			groups[source].puts = []readyCommand{{work: Work{URL: uri, Origin: "https://" + host, Site: host}}}
			groups[source].edges = []report.URL{{URI: uri, Origin: analysis.URI}}
			s := stores[source]
			before := s.syncCommits.Load()
			failure := errors.New("controlled combined-source sync failure")
			s.commitBatch = func(batch *pebble.Batch) error {
				if fault == "before-sync" {
					return failure
				}
				if err := batch.Commit(pebble.Sync); err != nil {
					return err
				}
				if fault == "after-sync" {
					return failure
				}
				return nil
			}
			err = q.commitRepeatedRoutedAnalysis(ctx, "combined", sources, source, groups, *event)
			if fault == "none" && err != nil || fault != "none" && !errors.Is(err, failure) {
				t.Fatal("incorrect commit result", err)
			}
			if got := s.syncCommits.Load() - before; got != 1 {
				t.Fatal("source and publication did not share exactly one sync", got)
			}
			path := filepath.Join(t.TempDir(), "recovered")
			if err := s.db.Checkpoint(path); err != nil {
				t.Fatal(err)
			}
			token := q.options.Layout.Shards[source].Token
			buckets := q.options.Layout.Buckets(source)
			s, err = OpenSpineStore(path, token, buckets, q.options.Layout.CacheMiB/len(stores), q.options.Policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			sources[source].Store = s
			// Both sides survive an acknowledged or ambiguous post-Sync result, and
			// neither survives a pre-Sync error. Replaying keeps the same routing ID.
			parts, err := s.RoutingParts(ctx, 0, 128)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if fault == "before-sync" {
				want = 0
			}
			if len(parts) != want {
				t.Fatal("split source/publication durability", len(parts), want)
			}
			view, err := s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			prior, err := codec.ReadRepeatedSourceReplay(ctx, spineEvidenceReader{store: s, view: view}, "combined", event.Profile, settings)
			view.reader.release()
			if err != nil || prior.Found != (want == 1) {
				t.Fatal("source receipt split from publication", prior, err)
			}
			if err = q.commitRepeatedRoutedAnalysis(ctx, "combined", sources, source, groups, *event); err != nil {
				t.Fatal(err)
			}
			parts, err = s.RoutingParts(ctx, 0, 128)
			if err != nil || len(parts) != 1 || len(parts[0].Work) != 1 || !parts[0].Work[0].Repeated {
				t.Fatal("replay changed repeated provenance or duplicated publication", parts, err)
			}
			view, err = s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := codec.ReadRepeatedSourceReplay(ctx, spineEvidenceReader{store: s, view: view}, "combined", event.Profile, settings)
			view.reader.release()
			if err != nil || !decision.Found || !decision.Repeated {
				t.Fatal("source classification was not durable", decision, err)
			}
		})
	}
}
