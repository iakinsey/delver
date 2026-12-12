package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestReadyDurableOutputReplayAndStaleLease(t *testing.T) {
	store, policy, _ := originTestStore(t)
	options := ReadyQueueOptions{Key: t.Name(), Strategy: BreadthFirst, MaxPending: 128, Policy: policy, Stores: []originLedger{store}}
	open := func() *ReadyQueue {
		q, err := NewReadyQueueRAM([]*Core{NewCore()}, options)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	original := readyPut(t, q, 3)
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	first := readyGet(t, q)
	if first.ID != original.ID {
		t.Fatal("message identity changed")
	}
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/page"}, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.SaveOutputs(first, []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate restart after output commit, before input completion. Store rows
	// are the queue: there is no separate publication acknowledgment to repair.
	rows, err := store.ReadyPage(context.Background(), "http://fixture.test", BreadthFirst, 128)
	if err != nil || len(rows) != 1 || !rows[0].Saved {
		t.Fatal(rows, err)
	}
	q = open()
	defer q.Close()
	if err = q.RestorePage(context.Background(), 0, rows); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	replayed := readyGet(t, q)
	if replayed.ID != first.ID || replayed.DeliveryID == first.DeliveryID {
		t.Fatal("replay identity or lease incorrect")
	}
	outputs, saved, err := q.LoadOutputs(replayed)
	if err != nil || !saved || len(outputs) != 1 || outputs[0].ID != output.ID {
		t.Fatal(outputs, saved, err)
	}
	if err = q.EndTransaction(first, true); err == nil {
		t.Fatal("old lease completed current delivery")
	}
	if err = q.EndTransaction(replayed, false); err != nil {
		t.Fatal(err)
	}
	retry := readyGet(t, q)
	if retry.Attempts != 1 || retry.DeliveryID == replayed.DeliveryID {
		t.Fatal("retry ownership incorrect")
	}
	if err = q.EndTransaction(replayed, true); err == nil {
		t.Fatal("retry accepted stale completion")
	}
	if err = q.EndTransaction(retry, true); err != nil {
		t.Fatal(err)
	}
	pending, failed, completed, err := store.PendingCount(context.Background())
	if err != nil || pending != 0 || failed != 0 || completed != 1 {
		t.Fatal(pending, failed, completed, err)
	}
}

func TestReadyDurableLateBlockRetiresLeaseWithoutRetry(t *testing.T) {
	store, policy, _ := originTestStore(t)
	q, err := NewReadyQueueRAM([]*Core{NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: BreadthFirst, MaxPending: 128, Policy: policy, Stores: []originLedger{store}})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	readyPut(t, q, 0)
	_ = q.Start()
	delivery := readyGet(t, q)
	if _, err = policy.Trigger("http://fixture.test/", "synthetic", "crawl", "run", 0); err == nil {
		t.Fatal("expected blocked incident")
	}
	if err = q.EndTransaction(delivery, false); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 0 || counts["pending"] != 0 || counts["known_url_fingerprints"] != 0 {
		t.Fatal(counts, err)
	}
	pending, _, _, err := store.PendingCount(context.Background())
	if err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
}

func TestReadyPurgeHoldsActivePermitUntilWorkerFinishes(t *testing.T) {
	store, policy, _ := originTestStore(t)
	q, err := NewReadyQueueRAM([]*Core{NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: BreadthFirst, ResidentHeads: true, MaxPending: 128, Policy: policy, Stores: []originLedger{store}})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var released atomic.Int64
	q.SetDispatchGate(func(context.Context) (func(), error) { return func() { released.Add(1) }, nil })
	readyPut(t, q, 0)
	_ = q.Start()
	blocked := readyGet(t, q)
	q.PauseDispatch(true)
	_, err = q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://unrelated.test/", Origin: "http://fixture.test/page", ScopeRoot: "http://fixture.test/"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://fixture.test/", "synthetic", "crawl", "run", 0); err == nil {
		t.Fatal("missing block")
	}
	match := func(uri string) bool { return strings.Contains(uri, "fixture.test") }
	if err = q.PurgeMatching(context.Background(), match); err != nil {
		t.Fatal(err)
	}
	if err = q.VerifyNoMatches(context.Background(), match); err != nil {
		t.Fatal(err)
	}
	if released.Load() != 0 {
		t.Fatal("cleanup released an executing permit")
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 1 || counts["purged_leases"] != 1 || counts["pending"] != 1 {
		t.Fatal(counts, err)
	}
	if _, _, err = q.LoadOutputs(blocked); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("purged output cache readable", err)
	}
	if err = q.EndTransaction(blocked, false); err != nil {
		t.Fatal(err)
	}
	if released.Load() != 1 {
		t.Fatal("purged lease did not release once", released.Load())
	}
	q.PauseDispatch(false)
	next := readyGet(t, q)
	var request message.FetcherRequest
	_ = json.Unmarshal(next.Message, &request)
	if request.URI != "http://unrelated.test/" || request.Origin != "" || request.ScopeRoot != "" {
		t.Fatal("cleanup damaged unrelated request or retained references", request)
	}
	if err = q.EndTransaction(next, true); err != nil {
		t.Fatal(err)
	}
	if released.Load() != 2 {
		t.Fatal("unrelated permit leaked", released.Load())
	}
}

func TestNativeHandoffPreservesRequestAndRetryMetadataAcrossRestart(t *testing.T) {
	store, policy, _ := originTestStore(t)
	options := ReadyQueueOptions{Key: t.Name(), Strategy: HostDiverse, MaxPending: 16, Policy: policy, Stores: []originLedger{store}, ResidentHeads: true}
	q, err := NewReadyQueueRAM([]*Core{NewCore()}, options)
	if err != nil {
		t.Fatal(err)
	}
	request := message.FetcherRequest{URI: "http://fixture.test/recovered", RequestID: "original-request", FrontierGeneration: "original-generation", QueuedAt: 123456789, Attempt: 3, Depth: 4, Hops: 2, Origin: "http://source.test/", ScopeRoot: "http://fixture.test/"}
	m, err := types.NewMessage(request, types.FetcherRequestType)
	if err != nil {
		t.Fatal(err)
	}
	m.Attempts = 2
	if err = q.Put(m, 0); err != nil {
		t.Fatal(err)
	}
	var storedRequest, storedExtra string
	if err = store.read.QueryRow("SELECT request_id,extra FROM requests WHERE url=?", request.URI).Scan(&storedRequest, &storedExtra); err != nil {
		t.Fatal(err)
	}
	t.Log("stored metadata", storedRequest, storedExtra)
	if storedRequest != string(request.RequestID) {
		t.Fatal("request identity changed before restart", storedRequest)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = NewReadyQueueRAM([]*Core{NewCore()}, options)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	delivery := readyGet(t, q)
	var recovered message.FetcherRequest
	if err = json.Unmarshal(delivery.Message, &recovered); err != nil {
		t.Fatal(err)
	}
	if delivery.ID != m.ID || delivery.Attempts != m.Attempts || recovered.RequestID != request.RequestID || recovered.FrontierGeneration != request.FrontierGeneration || recovered.QueuedAt != request.QueuedAt || recovered.Attempt != 3 || recovered.Depth != 4 || recovered.Hops != 2 {
		t.Fatal(delivery.ID, delivery.Attempts, recovered)
	}
	if err = q.EndTransaction(delivery, true); err != nil {
		t.Fatal(err)
	}
}
