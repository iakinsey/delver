package originfrontier

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/util"
	"github.com/iakinsey/delver/worker"
)

func TestNativeHTTPReportingPreservesHeadersRedirectsAndProtection(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>fixture</html>")
	}))
	defer server.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 4 << 20, Policy: policy}
	q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	client := util.NewHTTPClientWithConfig(config.HTTPClientConfig{Reporter: receiver, Protection: policy, Timeout: 2 * time.Second}).(interface {
		PerformContext(context.Context, string) (*http.Response, error)
	})
	response, err := client.PerformContext(flow.FetchAttempt(ctx), server.URL+"/start")
	if err != nil {
		t.Fatal("native cutover broke actual HTTP reporting", err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != "<html>fixture</html>" || hits.Load() != 2 {
		t.Fatal(string(body), hits.Load(), err)
	}
	drainNativeProjection(t, ctx, q)
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal("header/redirect facts lost", counts, err)
	}
	// Replaying a header receipt does not require another durable mutation.
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	before := sources[0].Store.syncCommits.Load()
	if err = receiver.Response(ctx, server.URL+"/final", 200); err != nil {
		t.Fatal(err)
	}
	if sources[0].Store.syncCommits.Load() != before {
		t.Fatal("duplicate response added a sync")
	}
	policy.Trigger(server.URL+"/blocked", "synthetic", "crawl", "run", 0)
	if response, err = client.PerformContext(flow.FetchAttempt(ctx), server.URL+"/blocked"); err == nil {
		response.Body.Close()
		t.Fatal("blocked destination fetched")
	}
	if hits.Load() != 2 {
		t.Fatal("protection allowed destination request", hits.Load())
	}
}

type nativeProjectionPollFixture struct {
	queue     *PagedQueue
	completed chan struct{}
}

func (p *nativeProjectionPollFixture) OnMessage(m types.Message) (interface{}, error) {
	return p.OnMessageContext(context.Background(), m)
}
func (p *nativeProjectionPollFixture) OnMessageContext(ctx context.Context, _ types.Message) (interface{}, error) {
	_, err := p.queue.ProjectReports(ctx)
	select {
	case p.completed <- struct{}{}:
	default:
	}
	return nil, err
}
func (*nativeProjectionPollFixture) OnComplete()               {}
func (p *nativeProjectionPollFixture) Wakeup() <-chan struct{} { return p.queue.ReportWakeup() }

func TestNativeHeaderWithoutAnalysisDrainsThroughExistingJob(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 4 << 20, Policy: policy}
	q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	poller := &nativeProjectionPollFixture{queue: q, completed: make(chan struct{}, 16)}
	manager := worker.NewJobManager(poller, nil, 25*time.Millisecond)
	go manager.Start()
	defer manager.Stop()
	select {
	case <-poller.completed:
	case <-time.After(time.Second):
		t.Fatal("initial job not delivered")
	}
	// No analysis or explicit projection invocation follows this header.
	if err = receiver.Response(ctx, "http://bodyless.test/", 204); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		counts, err := receiver.Counts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if counts.Known == 1 && counts.Visited == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("header fact stranded without analysis", counts)
		}
		time.Sleep(time.Millisecond)
	}
}
