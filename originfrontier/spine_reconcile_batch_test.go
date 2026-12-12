package originfrontier

import (
	"context"
	"fmt"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedReconciliationBatchesReadOnlyProgressWithOneSync(t *testing.T) {
	ctx := context.Background()
	q, stores, _, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	id := ""
	for i := 0; i < 8; i++ {
		profile := ownerEventProfile("batch.test", 0, int64(i+1))
		id = repetition.ProfileFamilyID(profile)
		event := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: id, Settings: settings, Profile: profile}
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
		commitRepeatedFixtureSource(t, q, event)
	}
	commits := func() int64 {
		var n int64
		for _, store := range stores {
			n += store.syncCommits.Load()
		}
		return n
	}
	before := commits()
	step, ack, err := q.ReconcileRepeatedOwnerPending(ctx, id, settings)
	if err != nil || !ack || step.WaitingSource || step.Limited || step.Cursor == "" {
		t.Fatal("bounded batch did not advance", step, ack, err)
	}
	if delta := commits() - before; delta != 1 {
		t.Fatal("read-only observations did not share one durable cursor update", delta)
	}
	if q.repeatedCompleted.Load() != 8 || q.repeatedLookupReuses.Load() != 7 {
		t.Fatal("batch hid work or repeated identical neighborhood searches", q.repeatedCompleted.Load(), q.repeatedLookupReuses.Load())
	}
	for turn := 0; !step.Done && turn < 8; turn++ {
		step, ack, err = q.ReconcileRepeatedOwnerPending(ctx, id, settings)
		if err != nil || !ack {
			t.Fatal(step, ack, err)
		}
	}
	if !step.Done {
		t.Fatal("quiet batch debt did not drain")
	}
}
