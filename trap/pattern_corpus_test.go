package trap

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

type patternNetwork struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Eligible bool   `json:"eligible"`
	Seed     int    `json:"seed"`
	Fanout   int    `json:"fanout"`
}

func corpusPage(t *testing.T, c patternNetwork, host string, observation int) PageEvidence {
	t.Helper()
	index := c.Seed + observation
	urlAt := func(n int) string {
		switch c.Kind {
		case "calendar":
			return fmt.Sprintf("https://%s/events/2026/12/%d", host, n)
		case "facets":
			return fmt.Sprintf("https://%s/catalog?color=%d&size=%d", host, n, n+1)
		case "session":
			return fmt.Sprintf("https://%s/index?session=%d", host, n)
		case "recursive":
			return "https://" + host + "/" + strings.Repeat("section/", n-c.Seed+3)
		default:
			return fmt.Sprintf("https://%s/page/%d", host, n)
		}
	}
	uri := urlAt(index)
	links := []string{}
	for j := 0; j < c.Fanout; j++ {
		links = append(links, urlAt(c.Seed+100+observation*c.Fanout+j))
	}
	content := Digest(fmt.Sprintf("harmless shared content %d", c.Seed))
	fingerprint := HashVector{1, 2, 3, 4, 5}
	switch c.Kind {
	case "independent":
		content = Digest(uri)
		fingerprint = HashVector{uint64(index*10 + 1), uint64(index*10 + 2), uint64(index*10 + 3)}
	case "mirror":
		links = []string{"https://reference.test/one", "https://reference.test/two"}
	case "terminal":
		links = nil
	case "revisit":
		uri = urlAt(c.Seed)
	case "missing":
		content = ""
		fingerprint = nil
	}
	p, e := BuildPageEvidence(uri, "", content, fingerprint, links, c.Kind != "missing")
	if e != nil {
		t.Fatal(e)
	}
	return p
}

func TestExpandedTrapControlledCorpus(t *testing.T) {
	var settings ExpandedSettings
	raw, e := os.ReadFile("testdata/pattern-calibrated-defaults.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &settings); e != nil {
		t.Fatal(e)
	}
	if settings != ExpandedDefault() {
		t.Fatal("defaults differ from calibrated settings")
	}
	for _, split := range []string{"calibration", "evaluation"} {
		t.Run(split, func(t *testing.T) {
			var corpus struct {
				Version  int
				Networks []patternNetwork
			}
			raw, e := os.ReadFile("testdata/pattern-" + split + ".json")
			if e != nil {
				t.Fatal(e)
			}
			if e = json.Unmarshal(raw, &corpus); e != nil {
				t.Fatal(e)
			}
			positives, controls, detected := 0, 0, 0
			for _, network := range corpus.Networks {
				t.Run(network.ID, func(t *testing.T) {
					var baseline string
					for naming := 0; naming < 3; naming++ {
						host := Digest(fmt.Sprintf("%d/%d/%s", network.Seed, naming, split))[:24] + ".test"
						var f Finding
						for i := 0; i < settings.Window; i++ {
							p := corpusPage(t, network, host, i)
							var e error
							f, e = ObservePattern(f, fmt.Sprint(i), host, int64(i+1), p, settings)
							if e != nil {
								t.Fatal(e)
							}
							if !network.Eligible && f.Status == "confirmed" {
								t.Fatal("independent control suppressed", f.Signals)
							}
						}
						if naming == 0 {
							baseline = f.Status
						} else if f.Status != baseline {
							t.Fatal("hostname-dependent decision", baseline, f.Status)
						}
					}
					if network.Eligible {
						positives++
						if baseline == "confirmed" {
							detected++
						} else {
							t.Errorf("eligible network not detected: %s", baseline)
						}
					} else {
						controls++
					}
				})
			}
			if positives < 20 || controls < 20 || float64(detected)/float64(positives) < .95 {
				t.Fatalf("corpus acceptance: detected %d/%d; controls %d", detected, positives, controls)
			}
			t.Logf("detected %d/%d eligible networks; zero exclusions in %d controls; three hostname assignments each", detected, positives, controls)
		})
	}
}
