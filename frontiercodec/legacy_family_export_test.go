package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/repetition"
)

func TestLegacyFamilyExportPreservesObservationIdentitiesAndMeasurements(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	var expected repetition.FamilyState
	var identity string
	for n := 0; n < 12; n++ {
		p := repeatedOwnerProfile(fmt.Sprintf("site-%d.test", n%3), int64(n+1))
		p.Event = fmt.Sprintf("original-event-%d", n)
		if identity == "" {
			identity = repetition.ProfileFamilyID(p)
		}
		next, e := PrepareRepeatedOwnerEvent(ctx, reader, RepeatedOwnerEvent{Identity: fmt.Sprintf("delivery-%d", n), FamilyID: identity, Settings: settings, Profile: p})
		if e != nil {
			t.Fatal(e)
		}
		applyOwnerRows(reader, next.Mutations)
		expected = next.State
	}
	key := "repeated/family/" + identity
	directoryKey := familyDirectoryKey(key)
	row, e := LegacyFamilyRecord(ctx, reader, Record{Key: directoryKey, Value: reader[string(directoryKey)]})
	if e != nil {
		t.Fatal(e)
	}
	var actual repetition.FamilyState
	if e = json.Unmarshal(row.Value, &actual); e != nil {
		t.Fatal(e)
	}
	if len(actual.Evidence) != 12 {
		t.Fatal("export lost evidence", len(actual.Evidence))
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatal("legacy export changed measurements, membership or window", actual, expected)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, e = LegacyFamilyRecord(canceled, reader, Record{Key: directoryKey, Value: reader[string(directoryKey)]}); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if _, e = LegacyFamilyRecord(ctx, reader, Record{Key: []byte("native/family-directory/invalid"), Value: reader[string(directoryKey)]}); e == nil {
		t.Fatal("unbound directory accepted")
	}
}
