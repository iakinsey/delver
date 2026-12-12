package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedReconciliationProgressWithConcurrentArrivals(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("stream.test", 1)
	id := repetition.ProfileFamilyID(p)
	want, seen := map[string]bool{}, map[string]bool{}
	appendEvent := func(i int) {
		t.Helper()
		p.Timestamp = int64(i + 1)
		identity := fmt.Sprintf("delivery-%d", i)
		next, err := PrepareRepeatedOwnerEvent(ctx, reader, RepeatedOwnerEvent{Identity: identity, FamilyID: id, Profile: p, Settings: settings})
		if err != nil {
			t.Fatal(err)
		}
		applyOwnerRows(reader, next.Mutations)
		want[repeatedEventReference(repetition.SettingsEpoch(settings), p.Site, identity)] = true
	}
	appendEvent(0)
	for i := 1; i <= 30; i++ {
		job, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
		if err != nil {
			t.Fatal(err)
		}
		observation, done, err := NextRepeatedOwnerObservation(ctx, reader, id, job.Cursor)
		if err != nil {
			t.Fatal(err)
		}
		if !done {
			seen[observation.Reference] = true
		}
		// Arrive after destination work but before its source acknowledgment.
		appendEvent(i)
		rows, ack, err := PrepareRepeatedOwnerReconcileAck(ctx, reader, id, job, observation.Reference, done)
		if err != nil || !ack {
			t.Fatal("arrival prevented active pass progress", i, ack, err)
		}
		applyOwnerRows(reader, rows)
		current, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
		if err != nil {
			t.Fatal("new input lost its pending pass", err)
		}
		if !done && (current.Generation != job.Generation || current.Cursor != observation.Reference || current.Cursor <= job.Cursor) {
			t.Fatal("active cursor was rewound", job, current)
		}
	}
	// Once arrivals stop, the coalesced pass must visit all retained profiles,
	// including those whose hash sorts behind the former cursor, then retire.
	complete := false
	for step := 0; step < 100; step++ {
		job, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
		if errors.Is(err, ErrNotFound) {
			complete = true
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		o, done, err := NextRepeatedOwnerObservation(ctx, reader, id, job.Cursor)
		if err != nil {
			t.Fatal(err)
		}
		if !done {
			seen[o.Reference] = true
		}
		rows, ack, err := PrepareRepeatedOwnerReconcileAck(ctx, reader, id, job, o.Reference, done)
		if err != nil || !ack {
			t.Fatal(ack, err)
		}
		applyOwnerRows(reader, rows)
	}
	if !complete {
		t.Fatal("quiet reconciliation did not drain")
	}
	for ref := range want {
		if !seen[ref] {
			t.Fatal("coalescing skipped retained evidence", ref)
		}
	}
}
