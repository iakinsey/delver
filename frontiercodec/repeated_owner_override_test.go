package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedOwnerExemptionPreservesEvidenceAndReplay(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	id := repetition.ProfileFamilyID(repeatedOwnerProfile("member-0.test", 1))
	var original repetition.FamilyState
	for n := 0; n < 3; n++ {
		p := repeatedOwnerProfile(fmt.Sprintf("member-%d.test", n), int64(n+1))
		change, err := PrepareRepeatedOwnerEvent(ctx, reader, RepeatedOwnerEvent{Identity: fmt.Sprint(n), FamilyID: id, Settings: settings, Profile: p})
		if err != nil {
			t.Fatal(err)
		}
		applyOwnerRows(reader, change.Mutations)
		original = cloneRepeatedFamily(change.State)
	}
	if !original.Confirmed {
		t.Fatal("fixture did not confirm")
	}
	for _, exempt := range []bool{true, false, true} {
		change, err := PrepareRepeatedOwnerExemption(ctx, reader, id, exempt)
		if err != nil || change.Replay || len(change.Mutations) == 0 || len(change.Mutations) > 128 {
			t.Fatal(change, err)
		}
		want := cloneRepeatedFamily(original)
		want.Exempt = exempt
		if !reflect.DeepEqual(want, change.State) {
			t.Fatal("override changed classification evidence")
		}
		for _, row := range change.Mutations {
			if strings.Contains(string(row.Key), "/observation/") || strings.Contains(string(row.Key), "event-receipt/") {
				t.Fatal("override rewrote a delivery observation", string(row.Key))
			}
		}
		applyOwnerRows(reader, change.Mutations)
		profiles, err := ReadRepeatedOwnerProfiles(ctx, reader, id)
		if err != nil || len(profiles) != 3 {
			t.Fatal("override lost observation identities", profiles, err)
		}
		replay, err := PrepareRepeatedOwnerExemption(ctx, reader, id, exempt)
		if err != nil || !replay.Replay || len(replay.Mutations) != 0 {
			t.Fatal(replay, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := PrepareRepeatedOwnerExemption(cancelled, reader, id, true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := PrepareRepeatedOwnerExemption(ctx, reader, "invalid", true); err == nil {
		t.Fatal("invalid family identity accepted")
	}
}
