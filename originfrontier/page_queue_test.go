package originfrontier

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func pageQueueFixture(t testing.TB) (*protection.Policy, string) {
	t.Helper()
	root := t.TempDir()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p, root
}
func testPagedQueue(t testing.TB, p *protection.Policy, root string, strategy Strategy) *PagedQueue {
	t.Helper()
	page, err := OpenPageEvents(context.Background(), filepath.Join(root, "events.sqlite"), "owner", allTestBuckets(), 4, p)
	if err != nil {
		t.Fatal(err)
	}
	q, err := NewPagedQueue([]*Core{NewCore()}, []*PageEvents{page}, ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 8, HistoryBytes: 4096, ResidentHeads: true, Policy: p})
	if err != nil {
		page.Close()
		t.Fatal(err)
	}
	return q
}
func TestPagedQueueRetainsColdPagesAndRestartsEveryTraversal(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			p, root := pageQueueFixture(t)
			q := testPagedQueue(t, p, root, strategy)
			defer func() { q.Close() }()
			requests := make([]message.FetcherRequest, 40)
			for i := range requests {
				requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://s%d.test/%d", i%10, i), Depth: i % 7}
			}
			if _, err := q.Discover(context.Background(), requests, false); err != nil {
				t.Fatal(err)
			}
			if err := q.Start(); err != nil {
				t.Fatal(err)
			}
			visited := map[string]bool{}
			for i := 0; i < 40; i++ {
				if i == 7 {
					if err := q.Close(); err != nil {
						t.Fatal(err)
					}
					q = testPagedQueue(t, p, root, strategy)
					if err := q.Start(); err != nil {
						t.Fatal(err)
					}
				}
				m := readyGet(t, q.ReadyQueue)
				var request message.FetcherRequest
				if err := json.Unmarshal(m.Message, &request); err != nil {
					t.Fatal(err)
				}
				if visited[request.URI] {
					t.Fatal("completed slot executed again", request.URI)
				}
				visited[request.URI] = true
				if err := q.EndTransaction(m, true); err != nil {
					t.Fatal(err)
				}
				counts, err := q.Counts()
				if err != nil {
					t.Fatal(err)
				}
				if counts["pending"]+counts["leased"]+counts["completed"] != 40 {
					t.Fatal("lost durable work", counts)
				}
				if counts["resident_pending"]+counts["leased"] > 8 {
					t.Fatal("unbounded resident work", counts)
				}
			}
			counts, err := q.Counts()
			if err != nil || counts["pending"] != 0 || counts["completed"] != 40 || q.Health() != "" {
				t.Fatal(counts, err, q.Health())
			}
		})
	}
}
func TestPagedQueueReplaysDurableOutputsWithStableMessageIdentity(t *testing.T) {
	p, root := pageQueueFixture(t)
	q := testPagedQueue(t, p, root, HostDiverse)
	defer func() { q.Close() }()
	if _, err := q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://fixture.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	first := readyGet(t, q.ReadyQueue)
	var request message.FetcherRequest
	_ = json.Unmarshal(first.Message, &request)
	out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: request, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.SaveOutputs(first, []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	if err = q.EndTransaction(first, false); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q = testPagedQueue(t, p, root, HostDiverse)
	_ = q.Start()
	next := readyGet(t, q.ReadyQueue)
	if next.ID != first.ID || next.Attempts != 1 {
		t.Fatal("retry identity/attempt changed", first, next)
	}
	outputs, saved, err := q.LoadOutputs(next)
	if err != nil || !saved || len(outputs) != 1 || outputs[0].ID != out.ID {
		t.Fatal(outputs, saved, err)
	}
	if err = q.EndTransaction(next, true); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["completed"] != 1 || counts["pending"] != 0 {
		t.Fatal(counts, err)
	}
}

func TestPagedQueuePurgeCancelsLeaseAndLeavesOtherSiteRunnable(t *testing.T) {
	p, root := pageQueueFixture(t)
	q := testPagedQueue(t, p, root, HostDiverse)
	defer q.Close()
	ctx := context.Background()
	if _, err := q.Discover(ctx, []message.FetcherRequest{{URI: "http://a.test/"}, {URI: "http://b.test/", Origin: "http://a.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	first := readyGet(t, q.ReadyQueue)
	var request message.FetcherRequest
	_ = json.Unmarshal(first.Message, &request)
	_, err := p.Trigger(request.URI, "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	match := func(raw string) bool { return raw == request.URI }
	if err = q.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = q.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = q.EndTransaction(first, true); err != nil {
		t.Fatal("purged delivery leaked ownership", err)
	}
	next := readyGet(t, q.ReadyQueue)
	_ = json.Unmarshal(next.Message, &request)
	if err = q.EndTransaction(next, true); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 0 || counts["pending"] != 0 || counts["completed"] != 1 || counts["purged"] != 1 {
		t.Fatal(counts, err)
	}
}
func TestPagedQueueCompletedHistoryDoesNotRemainInRefillNamespace(t *testing.T) {
	p, root := pageQueueFixture(t)
	q := testPagedQueue(t, p, root, HostDiverse)
	defer q.Close()
	if _, err := q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://fixture.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	m := readyGet(t, q.ReadyQueue)
	if err := q.EndTransaction(m, true); err != nil {
		t.Fatal(err)
	}
	frames, err := q.pages[0].Read(context.Background(), 0)
	if err != nil || len(frames) != 0 {
		t.Fatal("terminal history stayed in selection namespace", frames, err)
	}
}

func TestPagedOwnerFencesStalePageWithoutWaitingForStorage(t *testing.T) {
	p, root := pageQueueFixture(t)
	q := testPagedQueue(t, p, root, HostDiverse)
	defer q.Close()
	ctx := context.Background()
	requests := make([]message.FetcherRequest, 8)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://fixture.test/%d", i)}
	}
	if _, err := q.Discover(ctx, requests, true); err != nil {
		t.Fatal(err)
	}
	frames, err := q.pages[0].Read(ctx, 0)
	if err != nil || len(frames) != 1 {
		t.Fatal(frames, err)
	}
	stale := make([]StoredRequest, 8)
	for i := range stale {
		w, err := pageWork(frames[0], i, q.owners[0].pageID)
		if err != nil {
			t.Fatal(err)
		}
		stale[i].Work = w
	}
	_ = q.Start()
	for i := 0; i < 8; i++ {
		m := readyGet(t, q.ReadyQueue)
		if err = q.EndTransaction(m, true); err != nil {
			t.Fatal(err)
		}
	}
	began, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- q.pages[0].(*PageEvents).transact(ctx, func(tx *sql.Tx) error { close(began); <-release; return nil })
	}()
	<-began
	var once sync.Once
	unblock := func() { once.Do(func() { close(release); <-finished }) }
	defer unblock()
	reply := make(chan readyAnswer, 1)
	go func() { reply <- q.owners[0].call(ctx, readyCommand{kind: "restore_event", context: ctx, rows: stale}) }()
	select {
	case a := <-reply:
		if a.err != nil || a.added != 0 {
			t.Fatal("stale completed slots returned", a)
		}
	case <-time.After(time.Second):
		t.Fatal("resident owner waited for page storage")
	}
	unblock()
	counts, err := q.Counts()
	if err != nil || counts["resident_pending"] != 0 || counts["completed"] != 8 {
		t.Fatal(counts, err)
	}
}

func TestPagedQueueTerminalFailureRecoveryKeepsCachedOutputs(t *testing.T) {
	p, root := pageQueueFixture(t)
	q := testPagedQueue(t, p, root, HostDiverse)
	defer func() { q.Close() }()
	ctx := context.Background()
	if _, err := q.Discover(ctx, []message.FetcherRequest{{URI: "http://fixture.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	var original string
	for attempt := 0; attempt < 3; attempt++ {
		m := readyGet(t, q.ReadyQueue)
		if attempt == 0 {
			original = m.ID
			var request message.FetcherRequest
			_ = json.Unmarshal(m.Message, &request)
			out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: request, Success: true, HTTPCode: 200}, types.FetcherResponseType)
			if err != nil {
				t.Fatal(err)
			}
			if err = q.SaveOutputs(m, []types.Message{out}); err != nil {
				t.Fatal(err)
			}
		}
		if m.ID != original || m.Attempts != attempt {
			t.Fatal("retry identity/attempt changed", m)
		}
		if err := q.EndTransaction(m, false); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["failed"] != 1 || counts["completed"] != 0 || counts["pending"] != 0 {
		t.Fatal(counts, err)
	}
	records, err := q.Failed(0, 50)
	if err != nil || len(records) != 1 || records[0].Attempts != 3 {
		t.Fatal(records, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q = testPagedQueue(t, p, root, HostDiverse)
	if err = q.Recover(records[0].ID, false); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	m := readyGet(t, q.ReadyQueue)
	if m.ID != original || m.Attempts != 0 {
		t.Fatal("recovery identity/reset changed", m)
	}
	outputs, saved, err := q.LoadOutputs(m)
	if err != nil || !saved || len(outputs) != 1 {
		t.Fatal(outputs, saved, err)
	}
	if err = q.EndTransaction(m, true); err != nil {
		t.Fatal(err)
	}
	counts, err = q.Counts()
	if err != nil || counts["failed"] != 0 || counts["completed"] != 1 || counts["pending"] != 0 {
		t.Fatal(counts, err)
	}
}

// This measures cold-prefix dependence separately from the in-memory selector.
// A fast Core cannot compensate for a cold reader that reaches the only ready
// sibling origin by decoding every pending URL behind an unavailable origin.
func BenchmarkPagedCoolingPrefix(b *testing.B) {
	for _, count := range []int{128, 4096} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			for trial := 0; trial < b.N; trial++ {
				b.StopTimer()
				policy, root := pageQueueFixture(b)
				q := testPagedQueue(b, policy, root, BreadthFirst)
				requests := make([]message.FetcherRequest, count+1)
				for i := 0; i < count; i++ {
					requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://busy.shared.test/%d", i)}
				}
				requests[count] = message.FetcherRequest{URI: "http://ready.shared.test/"}
				if _, err := q.Discover(context.Background(), requests, false); err != nil {
					b.Fatal(err)
				}
				broker := flow.NewBroker(flow.ExecutionLimits{Concurrency: 64, HostConcurrency: 1})
				controller, err := flow.New(flow.WithBroker(context.Background(), broker), root, flow.Default(), nil)
				if err != nil {
					b.Fatal(err)
				}
				q.SetOriginAdmission(controller, 1, 64, 50000)
				other := controller.OriginAccount("other", 1)
				other.Observe("busy", "http://busy.shared.test", "pending")
				b.StartTimer()
				began := time.Now()
				if err := q.Start(); err != nil {
					b.Fatal(err)
				}
				select {
				case m := <-q.GetChannel():
					var got message.FetcherRequest
					if err := json.Unmarshal(m.Message, &got); err != nil || got.URI != "http://ready.shared.test/" {
						b.Fatal(got, err)
					}
					b.ReportMetric(float64(time.Since(began).Nanoseconds()), "ns/ready-sibling")
					if err := q.EndTransaction(m, true); err != nil {
						b.Fatal(err)
					}
				case <-time.After(20 * time.Second):
					b.Fatal("cold ready origin starved")
				}
				b.StopTimer()
				q.Close()
				other.Close()
				controller.Close()
				b.StartTimer()
			}
		})
	}
}

func TestPagedColdTraversalChoosesDepthHead(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			policy, root := pageQueueFixture(t)
			q := testPagedQueue(t, policy, root, strategy)
			defer q.Close()
			var shallow []message.FetcherRequest
			for i := 0; i < 128; i++ {
				shallow = append(shallow, message.FetcherRequest{URI: fmt.Sprintf("http://shared.test/shallow/%d", i), Depth: 1})
			}
			if _, err := q.Discover(context.Background(), shallow, false); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://shared.test/deep", Depth: 9}}, false); err != nil {
				t.Fatal(err)
			}
			if err := q.Start(); err != nil {
				t.Fatal(err)
			}
			m := readyGet(t, q.ReadyQueue)
			var request message.FetcherRequest
			if err := json.Unmarshal(m.Message, &request); err != nil {
				t.Fatal(err)
			}
			want := 1
			if strategy == DepthFirst {
				want = 9
			}
			if request.Depth != want {
				t.Fatal("cold tail hid the selected traversal head", strategy, request.Depth, want)
			}
			if err := q.EndTransaction(m, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
