package repetition

import (
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRedirectProfileBelongsToFinalContentHost(t *testing.T) {
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://independent.test/login"}, EffectiveURI: "https://auth.provider.test/entry", Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.TextField: "content with enough words to compare safely", features.AdversarialField: features.Adversarial{Structure: &trap.Observation{Signature: signature, Tokens: 20}}}}
	p, reason := Build(c, []string{"https://destination.test/"}, Default())
	require.Empty(t, reason)
	require.Equal(t, c.URI, p.RequestedURI)
	require.Equal(t, c.EffectiveURI, p.URI)
	require.Equal(t, "provider.test", p.Site)
	c.EffectiveURI = "file:///unsafe"
	_, reason = Build(c, nil, Default())
	require.Equal(t, "invalid_effective_uri", reason)
}
func TestDestinationVectorConfiguredBoundsAndLegacyRoundTrips(t *testing.T) {
	for _, n := range []int{0, 1, 128, 129, 256, 4096} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			original := make(DestinationVector, n)
			for i := range original {
				original[i] = ^uint64(0) - uint64(i)*1009
			}
			raw, err := json.Marshal(original)
			require.NoError(t, err)
			for relay := 0; relay < 3; relay++ {
				var decoded DestinationVector
				require.NoError(t, json.Unmarshal(raw, &decoded))
				if n == 0 {
					require.Empty(t, decoded)
				} else {
					require.Equal(t, []uint64(original), []uint64(decoded))
				}
				var opaque interface{}
				require.NoError(t, json.Unmarshal(raw, &opaque))
				raw, err = json.Marshal(opaque)
				require.NoError(t, err)
			}
		})
	}
	legacy := trap.HashVector{^uint64(0), 123}
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)
	var decoded DestinationVector
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, []uint64(legacy), []uint64(decoded))
	require.NoError(t, json.Unmarshal([]byte(`[18446744073709551615,123]`), &decoded))
	require.Equal(t, []uint64(legacy), []uint64(decoded))
	_, err = json.Marshal(make(DestinationVector, 4097))
	require.Error(t, err)
	require.Error(t, json.Unmarshal([]byte(`"v2:bad"`), &decoded))
}

func TestWideProfileRetainsLegacyReaderCompatibility(t *testing.T) {
	for _, n := range []int{128, 129, 256, 4096} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			original := Profile{URI: "http://content.test/", Site: "content.test", RequestedURI: "http://referrer.test/", Destinations: make(DestinationVector, n)}
			for i := range original.Destinations {
				original.Destinations[i] = ^uint64(0) - uint64(i)
			}
			raw, err := json.Marshal(original)
			require.NoError(t, err)
			var legacy struct {
				URI          string          `json:"uri"`
				Destinations trap.HashVector `json:"destinations"`
			}
			require.NoError(t, json.Unmarshal(raw, &legacy))
			require.Equal(t, original.URI, legacy.URI)
			var decoded Profile
			require.NoError(t, json.Unmarshal(raw, &decoded))
			require.Equal(t, original, decoded)
			if n > 128 {
				require.Empty(t, legacy.Destinations)
			} else {
				require.Equal(t, []uint64(original.Destinations), []uint64(legacy.Destinations))
			}
		})
	}
}
