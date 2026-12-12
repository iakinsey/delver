package originfrontier

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/extractors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeRedirectedExtractionUsesFinalLocationAndKeepsProtection(t *testing.T) {
	ctx := extractors.WithPreparedAnalysis(context.Background())
	policy, root := pageQueueFixture(t)
	settings := trap.Default()
	q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Traps: &settings}, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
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
	path := filepath.Join(root, "synthetic.html")
	if err := os.WriteFile(path, []byte("<html><body><main><section><p>Public documentation</p><a href='/guide'>Guide</a></section></main></body></html>"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://redirector.invalid/start"}, EffectiveURI: "http://destination.invalid/docs/", Success: true, HTTPCode: 200}, Features: map[string]interface{}{}}
	urls, err := extractors.NewUrlExtractor().(extractors.ContextExtractor).PerformContext(ctx, f, analysis)
	if err != nil {
		t.Fatal(err)
	}
	analysis.Features[features.UrlField] = urls
	adversarial, err := extractors.NewAdversarialExtractorWithConfig(config.LoadConfig()).(extractors.ContextExtractor).PerformContext(ctx, f, analysis)
	if err != nil {
		t.Fatal(err)
	}
	analysis.Features[features.AdversarialField] = adversarial
	if handled, err := q.CommitAnalysis(ctx, "redirected-delivery", analysis, nil, nil); err != nil || !handled {
		t.Fatal("redirected analysis failed", handled, err)
	}
	bad := adversarial.(features.Adversarial)
	observation := *bad.Structure
	observation.URI, observation.Site = analysis.URI, site.Key(analysis.URI)
	bad.Structure = &observation
	analysis.Features[features.AdversarialField] = bad
	if _, err := q.CommitAnalysis(ctx, "misattributed-delivery", analysis, nil, nil); err == nil {
		t.Fatal("accepted structure attributed to an unobserved redirector")
	}
	analysis.Features[features.AdversarialField] = adversarial
	if _, err := policy.Trigger(analysis.URI, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, err := q.CommitAnalysis(ctx, "blocked-redirector", analysis, nil, nil); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("final-location attribution bypassed requested-URL protection", err)
	}
}
