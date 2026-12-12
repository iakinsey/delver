package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/report"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func parallelRoutingQueue(t *testing.T) (*PagedQueue, []*SpineStore) {
	t.Helper()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, NativeSourceRouting: true, Strategy: HostDiverse, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}
	cores := []*Core{NewCore(), NewCore(), NewCore(), NewCore()}
	q, err := OpenSpineCaptureQueue(context.Background(), filepath.Join(root, "spine"), options, cores)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		q.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); receiver.Close() })
	if err := q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	var stores []*SpineStore
	for _, backend := range q.backends {
		stores = append(stores, backend.(*SpinePageBackend).Store)
	}
	return q, stores
}

func routingSiteForOwner(t *testing.T, q *PagedQueue, node int) string {
	t.Helper()
	for i := 0; i < 10000; i++ {
		host := fmt.Sprintf("node-%d-site-%d.test", node, i)
		if q.ownerIndex(host) == node {
			return host
		}
	}
	t.Fatal("owner fixture unavailable")
	return ""
}
func twoTargetRoutingFixture(t *testing.T, q *PagedQueue, sources []SpineReportSource) {
	t.Helper()
	source := routingSiteForOwner(t, q, 3)
	routing := &NativeRouting{Source: "http://" + source + "/"}
	for node := 0; node < 2; node++ {
		host := routingSiteForOwner(t, q, node)
		routing.Parts = append(routing.Parts, RoutingPart{Target: sources[node].Source, Work: []Work{{URL: "http://" + host + "/new", Origin: "http://" + host, Site: host}}})
	}
	if _, err := sources[3].Store.CommitEffects(context.Background(), NativeEffects{Identity: "two-independent-targets", AccountURLs: true, Routing: routing}); err != nil {
		t.Fatal(err)
	}
}

func TestSourceRoutingIndependentTargetsCommitAndRetireWhilePeerWaits(t *testing.T) {
	q, stores := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	twoTargetRoutingFixture(t, q, sources)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	stores[0].commitBatch = func(b *pebble.Batch) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return b.Commit(pebble.Sync)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	type answer struct {
		debt uint64
		err  error
	}
	done := make(chan answer, 1)
	go func() { debt, err := q.routeDiscoveryPass(ctx, sources); done <- answer{debt, err} }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("slow target never received work")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		pending, _, _, _ := stores[1].Counts()
		if pending == 1 && sources[3].Store.view.Load().RoutingRecords == 1 && !q.routingOwners[1].Load() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ready target waited for independent shard", pending, sources[3].Store.view.Load().RoutingRecords)
		}
		time.Sleep(time.Millisecond)
	}
	if q.routingOwners[1].Load() || !q.routingOwners[0].Load() {
		t.Fatal("completed target retained ownership or slow target released prematurely")
	}
	close(release)
	select {
	case result := <-done:
		if result.err != nil || result.debt != 0 {
			t.Fatal(result)
		}
	case <-ctx.Done():
		t.Fatal("routing pass did not join targets")
	}
	for i := range q.routingOwners {
		if q.routingOwners[i].Load() {
			t.Fatal("routing ownership leaked")
		}
	}
	for node := 0; node < 2; node++ {
		if pending, _, _, _ := stores[node].Counts(); pending != 1 {
			t.Fatal("independent target lost work", node, pending)
		}
	}
}

func TestSourceRoutingFailedTargetPreservesItsSourceAndRetiresSuccessfulPeer(t *testing.T) {
	q, stores := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	twoTargetRoutingFixture(t, q, sources)
	failure := errors.New("injected independent destination failure")
	stores[0].commitBatch = func(*pebble.Batch) error { return failure }
	debt, err := q.routeDiscoveryPass(context.Background(), sources)
	if !errors.Is(err, failure) || debt != 1 {
		t.Fatal("partial commit did not retain failed destination", debt, err)
	}
	if pending, _, _, _ := stores[0].Counts(); pending != 0 {
		t.Fatal("failed destination published work", pending)
	}
	if pending, _, _, _ := stores[1].Counts(); pending != 1 {
		t.Fatal("successful peer did not progress", pending)
	}
	parts, err := sources[3].Store.RoutingParts(context.Background(), 0, 128)
	if err != nil || len(parts) != 1 || parts[0].Target != sources[0].Source {
		t.Fatal("wrong source obligation retained", len(parts), err)
	}
	for i := range q.routingOwners {
		if q.routingOwners[i].Load() {
			t.Fatal("failed pass leaked routing ownership")
		}
	}
}
