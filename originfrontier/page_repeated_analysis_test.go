package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func repeatedAnalysisFixture(t *testing.T, host string, at int64, settings repetition.Settings) message.CompositeAnalysis {
	t.Helper()
	sig := make(trap.HashVector, 64)
	for i := range sig {
		sig[i] = uint64(i + 1)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://" + host + "/page"}, Success: true, HTTPCode: 200, Timestamp: at}, Features: map[string]interface{}{
		features.UrlField: []string{"https://destination.test/"}, features.TextField: "ordinary shared gateway welcome public community information directory contact documentation", features.AdversarialField: features.Adversarial{Structure: &trap.Observation{Signature: sig, Tokens: 20}}}}
	raw, err := repetition.PrepareEvidence(analysis, []string{"https://destination.test/"}, settings)
	if err != nil {
		t.Fatal(err)
	}
	analysis.AnalysisEvidence = &message.AnalysisEvidence{Version: 1, Repeated: raw}
	delete(analysis.Features, features.TextField)
	return analysis
}

func TestNativeAnalysisPinsRepeatedPublicationAcrossRetries(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprintf("source-routing=%v", routed), func(t *testing.T) {
			testNativeAnalysisPinsRepeatedPublicationAcrossRetries(t, routed)
		})
	}
}

func testNativeAnalysisPinsRepeatedPublicationAcrossRetries(t *testing.T, routed bool) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := repetition.Default()
			q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings, NativeSourceRouting: routed, NativeURLAccounting: routed}, []*Core{NewCore(), NewCore()})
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
			if routed {
				if err := q.EnableDedicatedRouting(); err != nil {
					t.Fatal(err)
				}
			}
			first := repeatedAnalysisFixture(t, "first.test", 1, settings)
			for i, host := range []string{"first.test", "second.test", "third.test"} {
				analysis := repeatedAnalysisFixture(t, host, int64(i+1), settings)
				requests := []message.FetcherRequest{{URI: fmt.Sprintf("https://destination.test/%d", i), Origin: analysis.URI}}
				handled, err := q.CommitAnalysis(ctx, fmt.Sprintf("delivery-%d", i), analysis, requests, []report.URL{{URI: requests[0].URI, Origin: analysis.URI}})
				if !handled || err != nil {
					t.Fatal("ordinary analysis commit failed", handled, err)
				}
			}
			if routed {
				for pass := 0; ; pass++ {
					count, err := q.RouteDiscoveries(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if count == 0 {
						break
					}
					if pass > 100 {
						t.Fatal("routing failed to drain bounded fixture")
					}
				}
			}
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			priorities := map[string]bool{}
			effects := 0
			for _, source := range sources {
				rows, err := source.Store.ReportEffects(ctx, 0, 128)
				if err != nil {
					t.Fatal(err)
				}
				effects += len(rows)
				for _, row := range rows {
					for _, seq := range row.Pages {
						frame, err := source.Store.Frame(ctx, seq)
						if err != nil {
							t.Fatal(err)
						}
						for _, work := range frame.Work {
							priorities[work.URL] = work.Repeated
						}
					}
				}
			}
			if len(priorities) != 3 || priorities["https://destination.test/0"] || priorities["https://destination.test/1"] || !priorities["https://destination.test/2"] {
				t.Fatal("family confirmation was not reflected in publication", priorities)
			}
			// Confirmation is now true, but replay must not produce a changed effect ID.
			requests := []message.FetcherRequest{{URI: "https://destination.test/0", Origin: first.URI}}
			handled, err := q.CommitAnalysis(ctx, "delivery-0", first, requests, []report.URL{{URI: requests[0].URI, Origin: first.URI}})
			if !handled || err != nil {
				t.Fatal("analysis replay failed", handled, err)
			}
			after := 0
			for _, source := range sources {
				rows, err := source.Store.ReportEffects(ctx, 0, 128)
				if err != nil {
					t.Fatal(err)
				}
				after += len(rows)
			}
			if after != effects {
				t.Fatal("family confirmation changed replay identity", effects, after)
			}
			decision, err := q.ObserveRepeatedAnalysis(ctx, "delivery-0", first, nil, settings)
			if err != nil || decision.Repeated || decision.FamilyID == "" {
				t.Fatal("original priority was not pinned", decision, err)
			}
			fresh := repeatedAnalysisFixture(t, "first.test", 4, settings)
			decision, err = q.ObserveRepeatedAnalysis(ctx, "new-delivery", fresh, nil, settings)
			if err != nil || !decision.Repeated {
				t.Fatal("new observation did not use confirmed family", decision, err)
			}
		})
	}
}
