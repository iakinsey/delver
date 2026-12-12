package originfrontier

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
)

func TestCompletionPreservesDelayedWorkAndTrapRestoration(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	work := Work{URL: "http://delayed.test/pending", Origin: "http://delayed.test", Site: "delayed.test", ReadyAt: time.Now().Add(time.Hour).UnixNano()}
	store := q.backends[q.ownerIndex(work.Site)].(*SpinePageBackend).Store
	if _, err = store.Append(ctx, "delayed-input", []Work{work}); err != nil {
		t.Fatal(err)
	}
	check := func(expected bool) {
		t.Helper()
		pending, err := q.HasUnexcludedWork(ctx)
		if err != nil || pending != expected {
			t.Fatal("incorrect completion eligibility", pending, expected, err)
		}
		counts, err := q.Counts()
		if err != nil || counts["pending_and_active"] != 1 {
			t.Fatal("completion query changed retained work", counts, err)
		}
	}
	check(true)
	if err = q.ImportLegacyTrapDecisions(ctx, []frontier.TrapDecision{{Site: work.Site, Family: "stored-family", Reason: "repeated_structure_and_discovery_with_low_novelty", Sites: 3, At: time.Now(), Settings: trap.Default()}}); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err = q.SetTrapAllowed(ctx, work.Site); err != nil {
		t.Fatal(err)
	}
	check(true)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = q.HasUnexcludedWork(cancelled); err == nil {
		t.Fatal("cancelled completion check succeeded")
	}
}
