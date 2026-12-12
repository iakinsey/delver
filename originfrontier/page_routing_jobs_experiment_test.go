package originfrontier

import (
	"context"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/worker"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type routingJobFixture struct{ q *PagedQueue }

func (r *routingJobFixture) OnMessage(m types.Message) (interface{}, error) {
	return r.OnMessageContext(context.Background(), m)
}
func (r *routingJobFixture) OnMessageContext(ctx context.Context, _ types.Message) (interface{}, error) {
	_, err := r.q.RouteDiscoveries(ctx)
	return nil, err
}
func (r *routingJobFixture) OnComplete()             {}
func (r *routingJobFixture) Wakeup() <-chan struct{} { return r.q.RoutingWakeup() }
func TestDedicatedRoutingJobsRetireReadyPeerWithoutReportTurns(t *testing.T) {
	q, stores := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	twoTargetRoutingFixture(t, q, sources)
	if err = q.EnableDedicatedRouting(); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var released sync.Once
	var calls atomic.Int32
	stores[0].commitBatch = func(b *pebble.Batch) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return b.Commit(pebble.Sync)
	}
	var jobs []worker.WorkerManager
	t.Cleanup(func() {
		released.Do(func() { close(release) })
		for _, job := range jobs {
			job.Stop()
		}
	})
	for i := 0; i < 4; i++ {
		job := worker.NewJobManager(&routingJobFixture{q: q}, nil, time.Second)
		jobs = append(jobs, job)
		go job.Start()
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("slow shard did not start")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		pending, _, _, _ := stores[1].Counts()
		if pending == 1 && stores[3].view.Load().RoutingRecords == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ready shard waited on slow peer or report turn", pending, stores[3].view.Load().RoutingRecords)
		}
		time.Sleep(time.Millisecond)
	}
	if !q.routingOwners[0].Load() {
		t.Fatal("slow owner unexpectedly completed")
	}
	released.Do(func() { close(release) })
	deadline = time.Now().Add(3 * time.Second)
	for q.routingDebt() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("job wakeups did not finish source retirement", q.routingDebt())
		}
		time.Sleep(time.Millisecond)
	}
	for node := 0; node < 2; node++ {
		pending, _, _, _ := stores[node].Counts()
		if pending != 1 {
			t.Fatal("lost or duplicated work", node, pending)
		}
	}
}
