package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

var _ queue.Queue = (*ReadyQueue)(nil)
var _ queue.OutputStore = (*ReadyQueue)(nil)

func readyTestQueue(t *testing.T, cores []*Core, strategy Strategy) *ReadyQueue {
	t.Helper()
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	q, err := NewReadyQueueRAM(cores, ReadyQueueOptions{Key: t.Name(), Strategy: strategy, Policy: p, MaxPending: 1024, ResidentHeads: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q
}
func readyGet(t *testing.T, q queue.Queue) types.Message {
	t.Helper()
	select {
	case m := <-q.GetChannel():
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("no ready delivery")
		return types.Message{}
	}
}
func readyPut(t *testing.T, q queue.Queue, depth int) types.Message {
	t.Helper()
	m, err := types.NewMessage(message.FetcherRequest{URI: "http://fixture.test/page", Depth: depth}, types.FetcherRequestType)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Put(m, 0); err != nil {
		t.Fatal(err)
	}
	return m
}
func TestReadyQueuePreservesMessagesAndDoesNotDoubleDeliver(t *testing.T) {
	q := readyTestQueue(t, []*Core{NewCore()}, HostDiverse)
	input := readyPut(t, q, 3)
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	got := readyGet(t, q)
	if got.ID != input.ID {
		t.Fatal("queue changed supplied identity")
	}
	if err := q.Put(input, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case duplicate := <-q.GetChannel():
		t.Fatal("duplicate lease", duplicate.ID)
	case <-time.After(40 * time.Millisecond):
	}
	if err := q.EndTransaction(got, true); err != nil {
		t.Fatal(err)
	}
}
func TestReadyQueueCachedOutputRetryDoesNotCreateRefetch(t *testing.T) {
	q := readyTestQueue(t, []*Core{NewCore()}, BreadthFirst)
	readyPut(t, q, 5)
	_ = q.Start()
	got := readyGet(t, q)
	out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/page"}, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.SaveOutputs(got, []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	readyPut(t, q, 1)
	if err = q.EndTransaction(got, false); err != nil {
		t.Fatal(err)
	}
	retry := readyGet(t, q)
	if retry.ID != got.ID {
		t.Fatal("retry changed identity")
	}
	cached, found, err := q.LoadOutputs(retry)
	if err != nil || !found || len(cached) != 1 || cached[0].ID != out.ID {
		t.Fatal(cached, found, err)
	}
	if err = q.EndTransaction(retry, true); err != nil {
		t.Fatal(err)
	}
	select {
	case extra := <-q.GetChannel():
		t.Fatal("late better path created an unsolicited refetch", extra.ID)
	case <-time.After(40 * time.Millisecond):
	}
}
func TestReadyQueueShardPeeksDoNotStarveOtherSites(t *testing.T) {
	cores := []*Core{NewCore(), NewCore()}
	names := []string{}
	next := 0
	for wanted := 0; wanted < 4; wanted++ {
		for {
			site := fmt.Sprintf("s%03d.test", next)
			next++
			if readyBucket(site, 2) == wanted%2 {
				names = append(names, site)
				break
			}
		}
	}
	id := uint64(1)
	for _, site := range names {
		for i := 0; i < 8; i++ {
			_, err := cores[readyBucket(site, 2)].Add(Work{ID: id, URL: fmt.Sprintf("http://%s/%d", site, i), Origin: "http://" + site, Site: site})
			if err != nil {
				t.Fatal(err)
			}
			id++
		}
	}
	q := readyTestQueue(t, cores, HostDiverse)
	_ = q.Start()
	sites := map[string]bool{}
	for i := 0; i < 4; i++ {
		m := readyGet(t, q)
		var r message.FetcherRequest
		_ = json.Unmarshal(m.Message, &r)
		for _, name := range names {
			if r.URI[:len("http://"+name)] == "http://"+name {
				sites[name] = true
			}
		}
		if err := q.EndTransaction(m, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(sites) != 4 {
		t.Fatal("shard query consumed unselected turns", sites, names)
	}
}
func TestObservedConsumeRetainsConcurrentBetterPath(t *testing.T) {
	a := NewActor(8)
	defer a.Stop(context.Background())
	ctx := context.Background()
	w := Work{ID: 1, URL: "http://a.test/", Origin: "http://a.test", Site: "a.test", Depth: 8}
	if _, err := a.Offer(ctx, []Work{w}); err != nil {
		t.Fatal(err)
	}
	w.Depth = 1
	if _, err := a.Offer(ctx, []Work{w}); err != nil {
		t.Fatal(err)
	}
	old := w
	old.Depth = 8
	if removed, err := a.ConsumeObserved(ctx, []Work{old}); err != nil || len(removed) != 0 {
		t.Fatal(removed, err)
	}
	stats, err := a.Stats(ctx)
	if err != nil || stats.Pending != 1 {
		t.Fatal(stats, err)
	}
}

func TestReadyQueuePauseCancelsCapacityWait(t *testing.T) {
	c := NewCore()
	_, err := c.Add(Work{ID: 1, URL: "http://fixture.test/", Origin: "http://fixture.test", Site: "fixture.test"})
	if err != nil {
		t.Fatal(err)
	}
	q := readyTestQueue(t, []*Core{c}, BreadthFirst)
	entered := make(chan struct{}, 1)
	q.SetDispatchGate(func(ctx context.Context) (func(), error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no capacity waiter")
	}
	q.PauseDispatch(true)
	deadline := time.Now().Add(time.Second)
	for q.waiting.Load() != nil {
		if time.Now().After(deadline) {
			t.Fatal("pause left a capacity waiter")
		}
		time.Sleep(time.Millisecond)
	}
	counts, err := q.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["pending"] != 1 || counts["leased"] != 0 {
		t.Fatal("pause changed work ownership", counts)
	}
}

func TestReadyQueueReadyOriginBeyondImmutablePage(t *testing.T) {
	core := NewCore()
	for n := 0; n < 40; n++ {
		name := fmt.Sprintf("s%03d.test", n)
		if _, err := core.Add(Work{ID: uint64(n + 1), URL: "http://" + name + "/", Origin: "http://" + name, Site: name}); err != nil {
			t.Fatal(err)
		}
	}
	q := readyTestQueue(t, []*Core{core}, BreadthFirst)
	broker := flow.NewBroker(flow.ExecutionLimits{Concurrency: 64, HostConcurrency: 1})
	ctx := flow.WithBroker(context.Background(), broker)
	controller, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	q.SetOriginAdmission(controller, 1, 64, 128)
	other := controller.OriginAccount("other", 1)
	defer other.Close()
	for n := 0; n < 32; n++ {
		other.Observe(fmt.Sprintf("busy-%d", n), fmt.Sprintf("http://s%03d.test", n), "pending")
	}
	_ = q.Start()
	got := readyGet(t, q)
	var request message.FetcherRequest
	_ = json.Unmarshal(got.Message, &request)
	if request.URI != "http://s032.test/" {
		t.Fatal("cached busy prefix hid runnable origin", request.URI)
	}
	if err = q.EndTransaction(got, true); err != nil {
		t.Fatal(err)
	}
}

func TestReadyQueuePauseReturnsUnsentLeaseWithoutRetry(t *testing.T) {
	core := NewCore()
	_, err := core.Add(Work{ID: 1, URL: "http://fixture.test/", Origin: "http://fixture.test", Site: "fixture.test"})
	if err != nil {
		t.Fatal(err)
	}
	q := readyTestQueue(t, []*Core{core}, BreadthFirst)
	released := make(chan struct{}, 2)
	q.SetDispatchGate(func(context.Context) (func(), error) { return func() { released <- struct{}{} }, nil })
	_ = q.Start()
	deadline := time.Now().Add(time.Second)
	for {
		counts, err := q.Counts()
		if err != nil {
			t.Fatal(err)
		}
		if counts["leased"] == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request not selected")
		}
		time.Sleep(time.Millisecond)
	}
	q.PauseDispatch(true)
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("unsent permit held while paused")
	}
	counts, err := q.Counts()
	if err != nil || counts["pending"] != 1 || counts["leased"] != 0 {
		t.Fatal(counts, err)
	}
	q.PauseDispatch(false)
	m := readyGet(t, q)
	if m.Attempts != 0 {
		t.Fatal("pause consumed a retry")
	}
	if err = q.EndTransaction(m, true); err != nil {
		t.Fatal(err)
	}
}
