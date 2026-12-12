package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestLateBlockBeforeRetryReleasesExecutionOwnership(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
			for attempt := 0; attempt < 3; attempt++ {
				t.Run(fmt.Sprintf("%s/shards%d/attempt%d", strategy, shards, attempt), func(t *testing.T) { testLateBlockLease(t, false, strategy, shards, attempt) })
			}
		}
	}
}
func TestLateBlockedReferrerPreservesRetryAndExecutionOwnership(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
			for attempt := 0; attempt < 3; attempt++ {
				t.Run(fmt.Sprintf("%s/shards%d/attempt%d", strategy, shards, attempt), func(t *testing.T) { testLateBlockLease(t, true, strategy, shards, attempt) })
			}
		}
	}
}
func testLateBlockLease(t *testing.T, sourceOnly bool, strategy Strategy, shards, attempt int) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, MaxAttempts: 3, NativeURLAccounting: true}, shards)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	slots := make(chan struct{}, 1)
	var active atomic.Int64
	q.SetDispatchGate(func(ctx context.Context) (func(), error) {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		active.Add(1)
		var once sync.Once
		return func() { once.Do(func() { active.Add(-1); <-slots }) }, nil
	})
	request := message.FetcherRequest{URI: "http://late-block.test/", Depth: 3, Hops: 2}
	if sourceOnly {
		request.URI = "http://allowed-referrer-child.test/"
		request.Origin = "http://late-block.test/"
		request.ScopeRoot = request.Origin
	}
	if _, err = q.Discover(ctx, []message.FetcherRequest{request}, true); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	first := readyGet(t, q.ReadyQueue)
	for n := 0; n < attempt; n++ {
		q.PauseDispatch(true)
		if err = q.EndTransaction(first, false); err != nil {
			t.Fatal(err)
		}
		q.PauseDispatch(false)
		first = readyGet(t, q.ReadyQueue)
	}
	if _, err = policy.Trigger("http://late-block.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	q.PauseDispatch(true)
	if err = q.EndTransaction(first, false); err != nil {
		t.Errorf("blocked failed delivery did not settle: %v", err)
	}
	counts, err := q.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["leased"] != 0 || active.Load() != 0 {
		t.Fatalf("blocked delivery retained execution ownership: leased=%d active=%d", counts["leased"], active.Load())
	}
	if sourceOnly && attempt < 2 {
		if counts["pending_and_active"] != 1 {
			t.Fatal("allowed child was discarded", counts)
		}
		q.PauseDispatch(false)
		retry := readyGet(t, q.ReadyQueue)
		var actual message.FetcherRequest
		if err = json.Unmarshal(retry.Message, &actual); err != nil {
			t.Fatal(err)
		}
		if retry.ID != first.ID || actual.Depth != request.Depth || actual.Hops != request.Hops || actual.URI != request.URI || actual.Origin != "" || actual.ScopeRoot != "" || retry.Attempts != attempt+1 {
			t.Fatalf("retry lost identity/attempt or retained blocked references: uri=%v origin=%q scope=%q attempts=%d", actual.URI == request.URI, actual.Origin, actual.ScopeRoot, retry.Attempts)
		}
		q.PauseDispatch(true)
		if err = q.EndTransaction(retry, true); err != nil {
			t.Fatal(err)
		}
	}
	if sourceOnly && attempt == 2 && counts["failed"] != 1 {
		t.Fatal("terminal allowed retry lost its failed record", counts)
	}
	q.PauseDispatch(false)
	if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: "http://allowed-after-block.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	select {
	case next := <-q.GetChannel():
		if err = q.EndTransaction(next, true); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("unrelated work could not acquire released capacity")
	}
	if active.Load() != 0 {
		t.Fatal("final execution ownership leaked", active.Load())
	}
}
