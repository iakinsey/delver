package frontiercodec

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// Discover fields through reflection so adding a durable field without updating
// the typed equality check fails this differential test.
func TestTypedCandidateEqualityCoversEveryPersistedField(t *testing.T) {
	base := CandidateRecord{ID: 1<<54 + 3, Candidate: frontierCandidateForTypedTest("https://example.test/a", 42)}
	base.Candidate.Origins = []int64{1<<54 + 9}
	var paths [][]int
	var visit func(reflect.Type, []int)
	visit = func(typ reflect.Type, path []int) {
		for i := 0; i < typ.NumField(); i++ {
			p := append(append([]int(nil), path...), i)
			field := typ.Field(i)
			if field.Type.Kind() == reflect.Struct {
				visit(field.Type, p)
			} else {
				paths = append(paths, p)
			}
		}
	}
	visit(reflect.TypeOf(base), nil)
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		var changed CandidateRecord
		if err = json.Unmarshal(raw, &changed); err != nil {
			t.Fatal(err)
		}
		field := reflect.ValueOf(&changed).Elem().FieldByIndex(path)
		switch field.Kind() {
		case reflect.String:
			field.SetString(field.String() + "changed")
		case reflect.Bool:
			field.SetBool(!field.Bool())
		case reflect.Int, reflect.Int64:
			field.SetInt(field.Int() + 1)
		case reflect.Slice:
			field.Index(0).SetInt(field.Index(0).Int() + 1)
		default:
			t.Fatalf("new persisted field needs differential coverage: %v", path)
		}
		before, _ := CandidateDigest(base)
		after, _ := CandidateDigest(changed)
		if before == after || equalCandidateState(base, changed) {
			t.Fatalf("missed persisted field: %v", path)
		}
	}
	nilOrigins := base
	nilOrigins.Candidate.Origins = nil
	emptyOrigins := base
	emptyOrigins.Candidate.Origins = []int64{}
	a, _ := CandidateDigest(nilOrigins)
	b, _ := CandidateDigest(emptyOrigins)
	if a != b || !equalCandidateState(nilOrigins, emptyOrigins) {
		t.Fatal("empty provenance differs from persisted representation")
	}
}

func BenchmarkCandidateStateChangeCheck(b *testing.B) {
	record := CandidateRecord{ID: 1<<54 + 3, Candidate: frontierCandidateForTypedTest("https://synthetic.example.test/path", 42)}
	record.Candidate.Origins = []int64{1<<54 + 5, 1<<54 + 6}
	b.Run("json-digest", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			a, e := CandidateDigest(record)
			if e != nil {
				b.Fatal(e)
			}
			c, e := CandidateDigest(record)
			if e != nil || a != c {
				b.Fatal(e)
			}
		}
	})
	b.Run("typed", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if !equalCandidateState(record, record) {
				b.Fatal("changed")
			}
		}
	})
}

// Compare the typed state directly while holding its authoritative owner. This
// is an in-memory change check, not a delivery receipt or optimistic read token.
// Empty/nil provenance have the same persisted omitempty representation.
func equalCandidateState(a, b CandidateRecord) bool {
	x, y := a.Candidate, b.Candidate
	return a.ID == b.ID && a.TrapExcluded == b.TrapExcluded &&
		x.Request == y.Request && x.Repeated == y.Repeated && x.NormalPinned == y.NormalPinned &&
		x.ExclusionPolicy == y.ExclusionPolicy && x.NextAttempt == y.NextAttempt &&
		x.LastFailure == y.LastFailure && x.Discovered == y.Discovered && x.State == y.State &&
		x.Sequence == y.Sequence && x.Terminal == y.Terminal && slices.Equal(x.Origins, y.Origins)
}
