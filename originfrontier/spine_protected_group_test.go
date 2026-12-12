package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

func TestProtectedOwnerGroupDurabilityAndPolicyBoundaries(t *testing.T) {
	for _, fault := range []string{"none", "late-policy", "before-sync", "after-sync"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, policy := ownerEventQueue(t, 1)
			s := stores[0]
			settings := trap.Default()
			observation := nativeTrapObservation("seed.test", 0, 0)
			id := trap.FamilyID(observation.Signature)
			if _, err := q.ApplyTrapOwnerEvent(ctx, codec.TrapOwnerEvent{Identity: "seed", FamilyID: id, At: 1, Observation: observation, Settings: settings}); err != nil {
				t.Fatal(err)
			}
			before := s.syncCommits.Load()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			var calls atomic.Int32
			failure := errors.New("controlled protected group sync failure")
			s.commitBatch = func(batch *pebble.Batch) error {
				call := calls.Add(1)
				if call == 1 {
					close(entered)
					<-release
				}
				if call == 2 && fault == "before-sync" {
					return failure
				}
				if err := batch.Commit(pebble.Sync); err != nil {
					return err
				}
				if call == 2 && fault == "after-sync" {
					return failure
				}
				return nil
			}
			barrier := make(chan error, 1)
			go func() {
				barrier <- s.submit(ctx, spineRequest{apply: func(_ *spineView, batch *pebble.Batch) error {
					return batch.Set([]byte("test-barrier"), []byte("ready"), nil)
				}}).err
			}()
			<-entered
			events := make([]codec.TrapOwnerEvent, 3)
			errorsOut := make(chan error, len(events))
			for i := range events {
				events[i] = codec.TrapOwnerEvent{Identity: fmt.Sprint(i), FamilyID: id, At: int64(i + 2), Observation: nativeTrapObservation(fmt.Sprintf("member-%d.test", i), 0, i+1), Settings: settings}
				go func(e codec.TrapOwnerEvent) { _, err := q.ApplyTrapOwnerEvent(ctx, e); errorsOut <- err }(events[i])
			}
			deadline := time.Now().Add(3 * time.Second)
			for len(s.writes) != len(events) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if len(s.writes) != len(events) {
				t.Fatal("fixture did not queue simultaneous owner operations")
			}
			if fault == "late-policy" {
				if _, err := policy.Trigger(events[0].Observation.URI, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			}
			once.Do(func() { close(release) })
			if err := <-barrier; err != nil {
				t.Fatal(err)
			}
			for range events {
				err := <-errorsOut
				if fault == "none" && err != nil || fault != "none" && err == nil {
					t.Fatal("incorrect grouped acknowledgment", fault, err)
				}
			}
			want := 1
			if fault == "none" {
				want = 4
				if s.syncCommits.Load() != before+2 || s.nativeGroupMembers.Load() < 2 {
					t.Fatal("waiting protected operations did not share one Sync", s.syncCommits.Load()-before, s.nativeGroupMembers.Load())
				}
			}
			if len(s.trapResident.heads[id].Family.Observations) != want {
				t.Fatal("cache published unacknowledged state or lost grouped updates")
			}
			if fault == "late-policy" {
				if s.failure.Load() != nil || s.syncCommits.Load() != before+1 {
					t.Fatal("policy rejection attempted Sync or poisoned owner")
				}
				return
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			var err error
			s, err = OpenSpineStore(layout.Shards[0].Path, layout.Shards[0].Token, layout.Buckets(0), layout.CacheMiB, policy)
			if err != nil {
				t.Fatal(err)
			}
			stores[0] = s
			q.backends[0] = &SpinePageBackend{Store: s}
			for _, event := range events {
				result, err := q.ApplyTrapOwnerEvent(ctx, event)
				if err != nil || result.Replay != (fault != "before-sync") {
					t.Fatal("grouped crash recovery changed delivery identity", result.Replay, err)
				}
			}
			view, err := s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			state, err := codec.ReadTrapOwnerSummary(ctx, spineEvidenceReader{store: s, view: view}, id)
			view.reader.release()
			if err != nil || state.Observations != 4 {
				t.Fatal("recovery lost or duplicated family observations", state.Observations, err)
			}
		})
	}
}
