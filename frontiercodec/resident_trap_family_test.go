package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func residentTrapFixture() trap.Family {
	signature := make([]uint64, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	return trap.Family{ID: "family", Signature: signature}
}
func residentTrapObservation(i int) trap.Observation {
	base := residentTrapFixture()
	site := fmt.Sprintf("member-%d.test", i%3)
	return trap.Observation{URI: "https://" + site + fmt.Sprintf("/page/%d", i), Site: site, Signature: base.Signature, Targets: trap.HashVector{uint64(i), uint64(i + 100)}, Patterns: trap.HashVector{uint64(i % 12)}, Destinations: []string{"destination.test"}, Links: 20, Tokens: 100, CrossSiteLinks: 1}
}
func TestResidentTrapFamilyPreservesReducerStateThroughCheckpointsReplayAndDeletedCursors(t *testing.T) {
	ctx := context.Background()
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	settings := trap.Default()
	initial := residentTrapFixture()
	s, err := OpenResidentTrapFamily(ctx, e, p, "trap/family/example", initial, settings)
	if err != nil {
		t.Fatal(err)
	}
	expected := residentTrapFixture()
	for i := 1; i <= 201; i++ {
		o := residentTrapObservation(i)
		advance := trap.AdvanceFamily(expected, o, &settings)
		expected = advance.Family
		revision, err := s.Observe(ctx, fmt.Sprint(i), o)
		if err != nil || revision != uint64(i) {
			t.Fatal(i, revision, err)
		}
		actual, err := s.Snapshot()
		if err != nil || !reflect.DeepEqual(actual, expected) {
			t.Fatal("changed existing detector evidence", i, err)
		}
	}
	var cursor []byte
	removed := 0
	for {
		next, n, err := s.CleanupEvents(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		removed += n
		cursor = next
		if n == 0 {
			break
		}
	}
	if removed != 200 {
		t.Fatal("checkpoint event cleanup", removed)
	}
	restored, err := OpenResidentTrapFamily(ctx, e, p, "trap/family/example", initial, settings)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := restored.Snapshot()
	if err != nil || !reflect.DeepEqual(actual, expected) {
		t.Fatal("checkpoint+tail replay changed evidence", err)
	}
	if revision, err := restored.Observe(ctx, "1", residentTrapObservation(1)); err != nil || revision != 1 {
		t.Fatal("old receipt missing after event cleanup", revision, err)
	}
	if _, err := restored.Observe(ctx, "1", residentTrapObservation(99)); err == nil {
		t.Fatal("changed replay accepted")
	}
	actual, err = restored.Snapshot()
	if err != nil || !reflect.DeepEqual(actual, expected) {
		t.Fatal("receipt replay rewound family", err)
	}
}

type residentFamilyUncertain struct{ Engine }

func (e *residentFamilyUncertain) Commit(ctx context.Context, rows []Mutation) error {
	err := e.Engine.Commit(ctx, rows)
	if err == nil && strings.Contains(string(rows[0].Key), "/event/") {
		return errors.New("synthetic lost acknowledgment")
	}
	return err
}
func TestResidentTrapFamilyFencesAmbiguousMutationAndRecoversExactlyOnce(t *testing.T) {
	ctx := context.Background()
	base, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	p := checkedPolicy(t)
	settings := trap.Default()
	initial := residentTrapFixture()
	s, err := OpenResidentTrapFamily(ctx, &residentFamilyUncertain{base}, p, "trap/family/example", initial, settings)
	if err != nil {
		t.Fatal(err)
	}
	o := residentTrapObservation(1)
	if _, err = s.Observe(ctx, "first", o); err == nil {
		t.Fatal("ambiguous write acknowledged")
	}
	if _, err = s.Snapshot(); err == nil {
		t.Fatal("unconfirmed owner state exposed")
	}
	restored, err := OpenResidentTrapFamily(ctx, base, p, "trap/family/example", initial, settings)
	if err != nil {
		t.Fatal(err)
	}
	if version, err := restored.Observe(ctx, "first", o); err != nil || version != 1 {
		t.Fatal(version, err)
	}
	expected := trap.AdvanceFamily(residentTrapFixture(), o, &settings).Family
	actual, err := restored.Snapshot()
	if err != nil || !reflect.DeepEqual(actual, expected) {
		t.Fatal("lost/duplicate detector update", err)
	}
}
