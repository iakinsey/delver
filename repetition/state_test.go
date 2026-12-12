package repetition

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRetainedEvidenceKeepsNewestSiteAndFamilyWindows(t *testing.T) {
	p := Default()
	p.SiteWindow = 3
	p.FamilyWindow = 5
	f := FamilyState{Family: Family{Sites: 41, Exempt: true}}
	for i, site := range []string{"a", "a", "a", "a", "b", "c", "c"} {
		f.Evidence = append(f.Evidence, Evidence{Site: site, Observation: Observation{Timestamp: int64(i + 1), Event: site, Eligible: true}})
	}
	// Storage iteration order does not determine retained observation order.
	for i, j := 0, len(f.Evidence)-1; i < j; i, j = i+1, j-1 {
		f.Evidence[i], f.Evidence[j] = f.Evidence[j], f.Evidence[i]
	}
	RetainEvidence(&f, p)
	var got []int64
	for _, e := range f.Evidence {
		got = append(got, e.Timestamp)
	}
	if !reflect.DeepEqual(got, []int64{3, 4, 5, 6, 7}) || f.SupportSites != 3 || f.Observations != 5 || !f.Confirmed || !f.Exempt || f.Sites != 41 {
		t.Fatal("retained detector state changed", got, f.Family)
	}
}

func TestSharedRepeatedStateKeepsLegacyWireFieldsAndIntegers(t *testing.T) {
	raw := []byte(`{"reason":"forwarded","last_live":9007199254740995,"id":9007199254740993,"uri":"https://fixture.test/","site":"fixture.test","family":"family","event":"event","timestamp":9007199254740997,"queued_at":9007199254740999,"epoch":"epoch"}`)
	var page PageState
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(page)
	if err != nil || string(encoded) != string(raw) {
		t.Fatal("legacy page record changed", err)
	}
	f := FamilyState{Family: Family{ID: "family"}, Evidence: []Evidence{{Site: "fixture.test", Observation: Observation{URI: page.URI, Timestamp: page.Timestamp}}}}
	encoded, err = json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	var observations []map[string]json.RawMessage
	if err = json.Unmarshal(fields["evidence"], &observations); err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || string(observations[0]["uri"]) != `"https://fixture.test/"` || string(observations[0]["timestamp"]) != "9007199254740997" || observations[0]["Observation"] != nil {
		t.Fatal("embedded evidence format changed")
	}
}
