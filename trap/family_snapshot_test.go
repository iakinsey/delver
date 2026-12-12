package trap

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestFamilySnapshotMatchesLegacyWithoutMutatingPublishedState(t *testing.T) {
	p := Default()
	f := Family{ID: "fixture", Signature: []uint64{1, 2, 3}}
	for n := 0; n < 240; n++ {
		o := Observation{Site: fmt.Sprintf("site-%d.test", n%13), URI: fmt.Sprintf("http://site-%d.test/%d", n%13, n), Patterns: []uint64{uint64(n % 17), uint64(n + 20)}, Targets: []uint64{uint64(n), uint64(n % 7)}, Destinations: []string{fmt.Sprintf("peer-%d.test", n%11)}, Links: 20, CrossSiteLinks: .9}
		before, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		var copy Family
		if err = json.Unmarshal(before, &copy); err != nil {
			t.Fatal(err)
		}
		want := AdvanceFamily(copy, o, &p)
		got := AdvanceFamilySnapshot(f, o, &p)
		if !reflect.DeepEqual(want, got) {
			t.Fatal("snapshot changed detector result", n)
		}
		after, err := json.Marshal(f)
		if err != nil || string(before) != string(after) {
			t.Fatal("published evidence mutated", n, err)
		}
		f = got.Family
	}
}
