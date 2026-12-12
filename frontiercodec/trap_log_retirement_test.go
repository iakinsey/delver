package frontiercodec

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func TestTrapCheckpointRetiresOnlyObsoleteEvents(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := trap.Default()
	settings.SiteWindow, settings.FamilyWindow, settings.MinimumSamples = 6, 12, 2
	var expected trap.Family
	var original TrapOwnerEvent
	for i := 0; i < 600; i++ {
		o := ownerTrapObservation(fmt.Sprintf("site-%d.test", i%3), i, i%5 == 0)
		event := TrapOwnerEvent{Identity: fmt.Sprint(i), FamilyID: trap.FamilyID(o.Signature), At: int64(i + 1), Observation: o, Settings: settings}
		if i == 0 {
			original = event
			expected = trap.Family{ID: event.FamilyID, Signature: append([]uint64(nil), o.Signature...)}
		}
		key := "trap/family/" + event.FamilyID
		// Always cold: reconstruction must work after every retirement, not just
		// while a resident family hides missing replay input.
		next, err := PrepareTrapOwnerEvent(ctx, reader, event, nil, "")
		if err != nil {
			t.Fatal(i, err)
		}
		if len(next.Mutations) > 128 {
			t.Fatal("retirement exceeded owner transaction bound", len(next.Mutations))
		}
		removed := 0
		for _, row := range next.Mutations {
			if row.Delete && bytes.HasPrefix(row.Key, trapLogKey(key, "event/")) {
				removed++
			}
		}
		if removed > 8 {
			t.Fatal("unbounded retirement", removed)
		}
		if i > 0 && i%17 == 0 {
			// Preparation interrupted before commit must leave the old replay
			// root and events intact.
			loaded, _, err := (FamilyParts{evidenceCodecReader{reader}}).LoadTrap(ctx, key)
			if err != nil || !reflect.DeepEqual(loaded, expected) {
				t.Fatal("uncommitted retirement changed evidence", i, err)
			}
		}
		expected = trap.AdvanceFamily(expected, o, &settings).Family
		applyOwnerRows(reader, next.Mutations)
		loaded, _, err := (FamilyParts{evidenceCodecReader{reader}}).LoadTrap(ctx, key)
		if err != nil || !reflect.DeepEqual(loaded, expected) {
			t.Fatal("retirement changed cold reconstruction", i, err)
		}
		count := 0
		for k := range reader {
			if bytes.HasPrefix([]byte(k), trapLogKey(key, "event/")) {
				count++
			}
		}
		if count > settings.FamilyWindow {
			t.Fatal("event input grew beyond retained window", i, count)
		}
	}
	// Old delivery identities survive physical log retirement. A queued replay
	// must neither append another observation nor regenerate decisions.
	replay, err := PrepareTrapOwnerEvent(ctx, reader, original, nil, "")
	if err != nil || !replay.Result.Replay || len(replay.Mutations) != 0 {
		t.Fatal("retirement removed replay receipt", err)
	}
}
