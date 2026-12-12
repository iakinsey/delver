package repetition

import (
	"github.com/iakinsey/delver/trap"
	"testing"
)

func TestIdentityRemainsCompatibleWithStoredDetectorKeys(t *testing.T) {
	settings := Default()
	const oldEpoch = "a8a032f96e0f1e5dfb53c6e84bf02327c94adf7f47c3a6237357d8afd7a817d8"
	if got := SettingsEpoch(settings); got != oldEpoch {
		t.Fatal("default compatibility epoch changed", got)
	}
	settings.Mode = "observe"
	settings.AdmissionShare = 50
	if got := SettingsEpoch(settings); got != oldEpoch {
		t.Fatal("scheduling controls changed stored evidence compatibility", got)
	}
	settings.TextSimilarity = .9
	if SettingsEpoch(settings) == oldEpoch {
		t.Fatal("analysis threshold did not invalidate incompatible evidence")
	}
	p := Profile{URI: "https://first.test/", Site: "first.test", Structure: trap.HashVector{1, 2, 3}, Text: trap.HashVector{4, 5, ^uint64(0)}, Destinations: DestinationVector{6, 7}}
	const oldFamily = "3cbada3967919919e5afcb4ed68fcc2e42a0d62d0df84fd25bd00d0af7d47dab"
	if got := ProfileFamilyID(p); got != oldFamily {
		t.Fatal("family fingerprint key changed", got)
	}
	p.URI = "https://renamed.test/"
	p.Site = "renamed.test"
	p.Event = "another-delivery"
	p.Timestamp = 99
	if got := ProfileFamilyID(p); got != oldFamily {
		t.Fatal("location or delivery identity changed content-family identity", got)
	}
}
