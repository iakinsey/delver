package crawler

import (
	"context"
	"errors"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

type recordingReport struct {
	edges     []report.URL
	responses int
}

func (r *recordingReport) Discover(_ context.Context, edges []report.URL) error {
	r.edges = append(r.edges, edges...)
	return nil
}
func (r *recordingReport) Response(context.Context, string, int) error { r.responses++; return nil }

func TestDiscoveryDedupDoesNotEraseSourceEdges(t *testing.T) {
	s := testService(t)
	s.extensions = []string{"pdf"}
	reporter := &recordingReport{}
	d := &Discovery{Service: s, Reporter: reporter, Scope: "open_web", MaxDepth: 10, MaxHops: 10}
	a := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://a.test/1"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.UrlField: []string{"https://b.test/2", "/new", "/skip.pdf", "/new#fragment", "https://b.test/2"}}}
	m, err := types.NewMessage(a, types.CompositeAnalysisType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.OnMessageContext(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 3 {
		t.Fatal(counts, err)
	}
	if len(reporter.edges) != 2 || reporter.responses != 1 {
		t.Fatal(reporter)
	}
}

type durableRecordedReport struct {
	recordingReport
	lookups int
}

func (r *durableRecordedReport) RecordedURLs(_ context.Context, uris []string) ([]bool, error) {
	r.lookups++
	known := make([]bool, len(uris))
	for i, uri := range uris {
		known[i] = uri == "https://b.test/recorded"
	}
	return known, nil
}
func TestDiscoveryDoesNotQueryReportHistoryOrDropSourceEdges(t *testing.T) {
	service := testService(t)
	reports := &durableRecordedReport{}
	discovery := &Discovery{Service: service, Reporter: reports, Scope: "open_web", MaxDepth: 10, MaxHops: 10}
	a := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://a.test/1"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.UrlField: []string{"https://b.test/recorded", "https://c.test/new"}}}
	m, err := types.NewMessage(a, types.CompositeAnalysisType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = discovery.OnMessage(m); err != nil {
		t.Fatal(err)
	}
	counts, err := service.Counts()
	if err != nil || counts["pending_and_active"] != 4 || len(reports.edges) != 2 || reports.lookups != 0 {
		t.Fatal(counts, reports, err)
	}
}

type rejectedSynchronousReport struct{}

func (*rejectedSynchronousReport) Discover(context.Context, []report.URL) error {
	return errors.New("unexpected synchronous discovery write")
}
func (*rejectedSynchronousReport) Response(context.Context, string, int) error {
	return errors.New("unexpected synchronous response write")
}

func TestNativeDiscoveryAndProjectionUseExistingWorkers(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	q, e := next.OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), next.ReadyQueueOptions{Key: "fixture", Strategy: next.BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy}, []*next.Core{next.NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	d := &Discovery{Service: q, Reporter: &rejectedSynchronousReport{}, Scope: "open_web", MaxDepth: 10, MaxHops: 10}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}, Features: map[string]interface{}{features.UrlField: []string{"http://target.test/page"}}}
	m, e := types.NewMessage(analysis, types.CompositeAnalysisType)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = d.OnMessageContext(ctx, m); e != nil {
		t.Fatal(e)
	}
	before, e := receiver.Counts(ctx)
	if e != nil || before.Known != 0 {
		t.Fatal("discovery waited for or bypassed native projection", before, e)
	}
	counts, e := q.Counts()
	if e != nil || counts["pending_and_active"] != 1 {
		t.Fatal(counts, e)
	}
	projection := &Projection{Queue: q}
	if _, e = projection.OnMessageContext(ctx, types.Message{}); e != nil {
		t.Fatal(e)
	}
	after, e := receiver.Counts(ctx)
	if e != nil || after.Known != 2 || after.Visited != 1 || after.Edges != 1 {
		t.Fatal(after, e)
	}
	if _, e = d.OnMessageContext(ctx, m); e != nil {
		t.Fatal(e)
	}
	counts, e = q.Counts()
	if e != nil || counts["pending_and_active"] != 1 {
		t.Fatal("replay duplicated pending work", counts, e)
	}
}

func TestNativePurgeDepthRetainsGraphCommitBeforeDiscovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	q, e := next.OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), next.ReadyQueueOptions{Key: "fixture", Strategy: next.BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, SynchronousGraph: true}, []*next.Core{next.NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	d := &Discovery{Service: q, Reporter: receiver, Scope: "open_web", MaxDepth: 10, MaxHops: 10}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true}, Features: map[string]interface{}{features.UrlField: []string{"http://target.test/"}}}
	m, e := types.NewMessage(analysis, types.CompositeAnalysisType)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = d.OnMessageContext(ctx, m); e != nil {
		t.Fatal(e)
	}
	counts, e := receiver.Counts(ctx)
	if e != nil || counts.Edges != 1 {
		t.Fatal("raw graph was deferred despite incoming purge depth", counts, e)
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		t.Fatal(e)
	}
	for _, source := range sources {
		events, e := source.Store.ReportEffects(ctx, 0, 128)
		if e != nil || len(events) != 0 {
			t.Fatal("synchronous graph path created unprojected edges", events, e)
		}
	}
}

func TestDiscoveryWorkerInvokesConfiguredNativeRepeatedEvidence(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	settings := repetition.Default()
	q, err := next.OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), next.ReadyQueueOptions{Key: root, Strategy: next.BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, []*next.Core{next.NewCore()})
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
	discovery := &Discovery{Service: q, Reporter: &rejectedSynchronousReport{}, Scope: "open_web", MaxDepth: 10, MaxHops: 10}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://source.test/"}, Success: true, HTTPCode: 200, Timestamp: 1}, Features: map[string]interface{}{features.UrlField: []string{"https://target.test/"}}}
	delivery, err := types.NewMessage(analysis, types.CompositeAnalysisType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := discovery.OnMessageContext(ctx, delivery); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := sources[0].Store.ReportEffects(ctx, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	sawSource := false
	for _, row := range rows {
		for _, update := range row.Repeated {
			for _, host := range update.Hosts {
				if host.Host == "source.test" && host.Reason == "structure_unavailable" && host.Family == "" {
					sawSource = true
				}
			}
		}
	}
	if !sawSource {
		t.Fatal("ordinary discovery bypassed configured evidence processing")
	}
	before := len(rows)
	if _, err := discovery.OnMessageContext(ctx, delivery); err != nil {
		t.Fatal(err)
	}
	rows, err = sources[0].Store.ReportEffects(ctx, 0, 128)
	if err != nil || len(rows) != before {
		t.Fatal("worker retry duplicated evidence or publication", len(rows), before, err)
	}
}
