package content_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// Unlike the detector-only corpus, this replay computes real text sketches,
// prepares durable evidence, removes body outputs, and analyzes that evidence.
func TestExpandedCorpusThroughRetentionAndHistoricalEvidence(t *testing.T) {
	policy, err := protection.AssessmentSnapshot(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	for _, split := range []string{"calibration", "evaluation"} {
		t.Run(split, func(t *testing.T) {
			var corpus struct {
				Networks []struct {
					ID, Kind     string
					Eligible     bool
					Seed, Fanout int
				}
			}
			raw, e := os.ReadFile("../trap/testdata/pattern-" + split + ".json")
			if e != nil {
				t.Fatal(e)
			}
			if e = json.Unmarshal(raw, &corpus); e != nil {
				t.Fatal(e)
			}
			positive, detected, controls := 0, 0, 0
			for _, network := range corpus.Networks {
				var expected string
				for naming := 0; naming < 3; naming++ {
					host := trap.Digest(fmt.Sprintf("%s/%d/%s", split, naming, network.ID))[:24] + ".test"
					location := func(n int) string {
						switch network.Kind {
						case "calendar":
							return fmt.Sprintf("https://%s/events/2026/12/%d", host, n)
						case "facets":
							return fmt.Sprintf("https://%s/catalog?color=%d&size=%d", host, n, n+1)
						case "session":
							return fmt.Sprintf("https://%s/index?session=%d", host, n)
						case "recursive":
							return "https://" + host + "/" + strings.Repeat("section/", n-network.Seed+3)
						default:
							return fmt.Sprintf("https://%s/page/%d", host, n)
						}
					}
					var finding trap.Finding
					for i := 0; i < settings.Expanded.Window; i++ {
						uri := location(network.Seed + i)
						text := strings.Repeat(fmt.Sprintf("Harmless public catalog family %d. Available items and reference information. ", network.Seed), 8)
						links := features.URIs{}
						for j := 0; j < network.Fanout; j++ {
							links = append(links, location(network.Seed+100+i*network.Fanout+j))
						}
						switch network.Kind {
						case "independent":
							// Shared boilerplate with distinct forum posts, articles,
							// directory entries, or pagination content must remain live.
							text += fmt.Sprintf(" Article %d: %s", i, trap.Digest(fmt.Sprint(network.Seed+i)))
						case "mirror":
							links = features.URIs{"https://reference.test/one", "https://reference.test/two"}
						case "terminal":
							links = nil
						case "revisit":
							uri = location(network.Seed)
						}
						c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.TextField: text, features.UrlField: links}}
						if network.Kind == "missing" {
							delete(c.Features, features.TextField)
						}
						prepared, e := content.PrepareWithTraps(c, fmt.Sprint(i), repetition.Default(), policy, false, &settings)
						if e != nil || content.HasBody(prepared) {
							t.Fatal(network.ID, "evidence preparation/retention", e)
						}
						profile, e := content.TrapEvidence(prepared)
						if e != nil {
							t.Fatal(network.ID, e)
						}
						finding, e = trap.ObservePattern(finding, fmt.Sprint(i), host, int64(i+1), profile, settings.Expanded)
						if e != nil {
							t.Fatal(network.ID, e)
						}
						if !network.Eligible && finding.Status == "confirmed" {
							t.Fatal(network.ID, "legitimate observation automatically excluded")
						}
					}
					if naming == 0 {
						expected = finding.Status
					} else if finding.Status != expected {
						t.Fatal(network.ID, "hostname-dependent classification")
					}
				}
				if network.Eligible {
					positive++
					if expected == "confirmed" {
						detected++
					}
				} else {
					controls++
				}
			}
			if positive < 20 || controls < 20 || float64(detected)/float64(positive) < .95 {
				t.Fatalf("historical evidence detection %d/%d; legitimate controls %d", detected, positive, controls)
			}
		})
	}
}
