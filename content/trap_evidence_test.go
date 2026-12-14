package content

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
)

func TestTrapEvidenceRetainsLiveHistoricalParityWithoutBodyOutputs(t *testing.T) {
	policy, e := protection.AssessmentSnapshot(1, nil)
	if e != nil {
		t.Fatal(e)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	original := fixture()
	before, e := TrapEvidence(original)
	if e != nil {
		t.Fatal(e)
	}
	for _, retain := range []bool{false, true} {
		prepared, e := PrepareWithTraps(original, "delivery", repetition.Default(), policy, retain, &settings)
		if e != nil {
			t.Fatal(e)
		}
		if prepared.AnalysisEvidence.Version != 2 {
			t.Fatal("expanded evidence version missing")
		}
		if !retain && HasBody(prepared) {
			t.Fatal("body or ngrams retained")
		}
		after, e := TrapEvidence(prepared)
		if e != nil {
			t.Fatal(e)
		}
		a, _ := json.Marshal(before)
		b, _ := json.Marshal(after)
		if string(a) != string(b) {
			t.Fatal("live and historical observations differ", string(a), string(b))
		}
		if strings.Contains(string(prepared.AnalysisEvidence.Traps), original.Features[features.TextField].(string)) {
			t.Fatal("body copied into evidence")
		}
		prepared.EffectiveURI = "https://other.test/"
		if _, e = TrapEvidence(prepared); e == nil {
			t.Fatal("evidence attributed to an unobserved redirect location")
		}
	}
}

func TestHistoricalTrapEvidenceDoesNotInventUnavailableContent(t *testing.T) {
	c := fixture()
	delete(c.Features, features.TextField)
	p, e := TrapEvidence(c)
	if e != nil {
		t.Fatal(e)
	}
	if p.ContentAvailable || p.ContentDigest != "" || p.Coverage != "content_unavailable" {
		t.Fatal(p)
	}
	c = fixture()
	c.Features[features.TextField] = strings.Repeat("x", (256<<10)+1)
	p, e = TrapEvidence(c)
	if e != nil {
		t.Fatal(e)
	}
	if p.ContentAvailable || p.Coverage != "text_limit" {
		t.Fatal(p.Coverage)
	}
}

func TestExpandedPreparationDoesNotSilentlyOmitInvalidEvidence(t *testing.T) {
	policy, e := protection.AssessmentSnapshot(1, nil)
	if e != nil {
		t.Fatal(e)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	c := fixture()
	c.EffectiveURI = "not a valid response location"
	if _, e = PrepareWithTraps(c, "delivery", repetition.Default(), policy, false, &settings); e == nil {
		t.Fatal("invalid response location silently discarded trap evidence")
	}
}
