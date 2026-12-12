package crawler

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestLegacyRedirectRepairKeepsExactFingerprintAndRecomputesLinkContext(t *testing.T) {
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://old.test/start"}, EffectiveURI: "https://final.test/page"}, Features: map[string]interface{}{features.UrlField: features.URIs{"https://final.test/child"}}}
	observation := trap.NewStructure().Observation(analysis.URI, []string{"https://final.test/child"})
	observation.Tokens = 12
	for i := range observation.Signature {
		observation.Signature[i] = ^uint64(0) - uint64(i)
	}
	analysis.Features[features.AdversarialField] = features.Adversarial{Structure: &observation}
	raw, err := json.Marshal(analysis)
	if err != nil {
		t.Fatal(err)
	}
	var decoded message.CompositeAnalysis
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if err = repairLegacyRedirect(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	var corrected features.Adversarial
	if err = decoded.Load(features.AdversarialField, &corrected); err != nil {
		t.Fatal(err)
	}
	got := corrected.Structure
	if got.URI != analysis.EffectiveURI || got.Site != site.Key(analysis.EffectiveURI) || got.CrossSiteLinks != 0 || len(got.Destinations) != 0 || got.Tokens != 12 {
		t.Fatal(got)
	}
	if len(got.Signature) != len(observation.Signature) {
		t.Fatal("lost structural signature")
	}
	for i, v := range got.Signature {
		if v != observation.Signature[i] {
			t.Fatal("rounded uint64 signature", i, v, observation.Signature[i])
		}
	}
	once, _ := json.Marshal(decoded)
	if err = repairLegacyRedirect(once, &decoded); err != nil {
		t.Fatal(err)
	}
	twice, _ := json.Marshal(decoded)
	if !bytes.Equal(once, twice) {
		t.Fatal("repair is not idempotent")
	}
	observation.URI = "https://unrelated.test/"
	observation.Site = "unrelated.test"
	analysis.Features[features.AdversarialField] = features.Adversarial{Structure: &observation}
	raw, _ = json.Marshal(analysis)
	json.Unmarshal(raw, &decoded)
	if err = repairLegacyRedirect(raw, &decoded); err == nil {
		t.Fatal("silently repaired unknown attribution")
	}
}
