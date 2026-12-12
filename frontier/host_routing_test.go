package frontier

import (
	"github.com/iakinsey/delver/repetition"
	"testing"
)

func TestHostRoutingMatchesRetainedExactHostMembership(t *testing.T) {
	window := []repetition.Observation{
		{URI: "https://a.example.test/1", Family: "one", Eligible: true},
		{URI: "https://a.example.test/2", Family: "two", Eligible: true},
		{URI: "http://b.example.test/", Family: "two", Eligible: true},
		{URI: "https://a.example.test/3", Family: "one", Eligible: true},
		{URI: "https://bücher.example.test/a", Family: "one", Eligible: true},
		{URI: "http://xn--bcher-kva.example.test/b", Reason: "ineligible"},
		{URI: "http://[2001:db8::1]/a", Family: "two", Eligible: true},
		{URI: "not-a-url", Reason: "invalid_uri"},
	}
	for _, threshold := range []float64{.5, .8, 1} {
		settings := repetition.Default()
		settings.HostDominance = threshold
		got := BuildHostRouting(window, "example.test", "epoch", settings)
		for _, observation := range window {
			want := repeatedHostMembership(window, observation.URI, "example.test", "epoch", settings)
			if got.Epoch != want.Epoch || got.Hosts[repeatedHostname(observation.URI)] != want.Family {
				t.Fatal("host routing changed membership", threshold)
			}
		}
		if got.Hosts["unobserved.test"] != "" {
			t.Fatal("unobserved exact host inherited family")
		}
	}
}
