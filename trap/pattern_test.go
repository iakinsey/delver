package trap

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestPatternShapeRetainsIndependentLiteralPaths(t *testing.T) {
	for _, raw := range []string{"https://example.test/events/2026/12/13/", "https://example.test/a/a/a/", "https://example.test/products?color=blue&page=2"} {
		p, e := Shape(raw)
		if e != nil || p.Pattern == "" {
			t.Fatal(p, e)
		}
	}
	a, _ := Shape("https://example.test/articles/report2026")
	b, _ := Shape("https://example.test/articles/other2026")
	if a.Pattern == b.Pattern {
		t.Fatal("alphanumeric paths collapsed")
	}
	a, _ = Shape("https://example.test/a/a/a/")
	b, _ = Shape("https://example.test/a/a/a/a/")
	if a.Pattern != b.Pattern {
		t.Fatal("recursive scopes grow with depth", a, b)
	}
}
func patternEvidence(t *testing.T, uri string, distinct bool) PageEvidence {
	t.Helper()
	links := []string{}
	for j := 0; j < 8; j++ {
		links = append(links, fmt.Sprintf("https://example.test/page/%d", j+500+int(hash(uri)%100000)*10))
	}
	fingerprint := HashVector{1, 2, 3, 4, 5}
	if distinct {
		fingerprint = HashVector{101, 102, 103, 104, 105}
	}
	p, e := BuildPageEvidence(uri, "", Digest("same harmless content"), fingerprint, links, true)
	if e != nil {
		t.Fatal(e)
	}
	if distinct {
		p.ContentDigest = Digest(uri)
	}
	return p
}
func TestPatternRequiresIndependentEvidenceInSeparateWindows(t *testing.T) {
	s := ExpandedDefault()
	var f Finding
	for i := 0; i < 2*s.MinimumSamples; i++ {
		p := patternEvidence(t, fmt.Sprintf("https://example.test/page/%d", i), false)
		var e error
		f, e = ObservePattern(f, fmt.Sprint(i), "example.test", int64(i+1), p, s)
		if e != nil {
			t.Fatal(e)
		}
		if i < 2*s.MinimumSamples-1 && f.Status == "confirmed" {
			t.Fatal("confirmed before two windows")
		}
	}
	if f.Status != "confirmed" {
		t.Fatal(f.Status, f.Signals)
	}
	before, _ := json.Marshal(f)
	copy, e := ObservePattern(f, "9", "example.test", 10, patternEvidence(t, "https://example.test/page/9", false), s)
	after, _ := json.Marshal(copy)
	if e != nil || string(before) != string(after) {
		t.Fatal("replay changed finding", e)
	}
	copy, e = ObservePattern(f, "old", "example.test", 1, patternEvidence(t, "https://example.test/page/11", false), s)
	after, _ = json.Marshal(copy)
	if e != nil || string(before) != string(after) {
		t.Fatal("old history replaced live finding", e)
	}
}
func TestPatternNeverSuppressesIndependentPaginationOrMirrors(t *testing.T) {
	for _, mode := range []string{"productive", "mirror", "missing", "revisit"} {
		t.Run(mode, func(t *testing.T) {
			s := ExpandedDefault()
			var f Finding
			for i := 0; i < 30; i++ {
				uri := fmt.Sprintf("https://example.test/page/%d", i)
				p := patternEvidence(t, uri, false)
				switch mode {
				case "productive":
					p.ContentDigest = Digest(fmt.Sprint(i))
					for j := range p.Content {
						p.Content[j] = uint64(i*100 + j + 50)
					}
				case "mirror":
					p.OutgoingCount = 0
					p.Outgoing = nil
					p.VariableLinks = 0
				case "missing":
					p.ContentAvailable = false
					p.Content = nil
					p.ContentDigest = ""
				case "revisit":
					p = patternEvidence(t, "https://example.test/page/1", false)
				}
				var e error
				f, e = ObservePattern(f, fmt.Sprint(i), "example.test", int64(i+1), p, s)
				if e != nil {
					t.Fatal(e)
				}
				if f.Status == "confirmed" || f.Status == "suppressed" {
					t.Fatal("legitimate control classified", mode, f.Signals)
				}
			}
		})
	}
}
func TestPatternEvidenceBoundsAndSettings(t *testing.T) {
	s := ExpandedDefault()
	s.ContentSimilarity = 2
	if s.Validate() == nil {
		t.Fatal("threshold accepted")
	}
	if _, e := Shape("https://example.test/" + strings.Repeat("a", 8200)); e == nil {
		t.Fatal("URL bound ignored")
	}
	p := patternEvidence(t, "https://example.test/page/1", false)
	p.Shape.Pattern = "/unrelated"
	if p.Validate() == nil {
		t.Fatal("forged shape accepted")
	}
	if e := SurveyDefault().Validate(); e != nil {
		t.Fatal(e)
	}
}

func TestRecordedCyclesAreSupportingEvidenceNotAutomaticExclusions(t *testing.T) {
	s := ExpandedDefault()
	links := []string{}
	for i := 0; i < 5; i++ {
		links = append(links, fmt.Sprintf("https://example.test/page/%d", i))
	}
	var f Finding
	for i := 0; i < 20; i++ {
		p, e := BuildPageEvidence(links[i%5], "", Digest("shared harmless mirror"), HashVector{1, 2, 3}, links, true)
		if e != nil {
			t.Fatal(e)
		}
		f, e = ObservePattern(f, fmt.Sprint(i), "example.test", int64(i+1), p, s)
		if e != nil {
			t.Fatal(e)
		}
		if f.Status == "confirmed" || f.Status == "suppressed" {
			t.Fatal("closed mirror alone excluded", f.Signals)
		}
	}
	found := false
	for _, signal := range f.Signals {
		if signal.Mechanism == "navigation_cycle" {
			found = true
			if signal.Enforceable {
				t.Fatal("uncalibrated cycle used for exclusion")
			}
		}
	}
	if !found {
		t.Fatal("recorded cycle not observed", f.Signals)
	}
}

func TestPatternEvidenceRejectsUndeclaredFingerprintAndCoverageData(t *testing.T) {
	p := patternEvidence(t, "https://example.test/page/1", false)
	for _, corrupt := range []func(*PageEvidence){
		func(p *PageEvidence) { p.Coverage = "unbounded page text" },
		func(p *PageEvidence) { p.ContentDigest = strings.Repeat("z", 64) },
		func(p *PageEvidence) { p.Family = "unhashed page text" },
		func(p *PageEvidence) { p.SourceHash = Digest("invented source") },
		func(p *PageEvidence) { p.VariableLinks = p.OutgoingCount + 1 },
	} {
		copy := p
		corrupt(&copy)
		if copy.Validate() == nil {
			t.Fatal("invalid evidence accepted", copy.Coverage)
		}
	}
	p, e := BuildPageEvidence(p.URI, "legacy unavailable referrer", p.ContentDigest, p.Content, nil, true)
	if e != nil || p.Source != "" {
		t.Fatal("unavailable referrer should not invalidate the response observation", p, e)
	}
}

func TestMaximumPatternWindowStaysWithinDurableByteBudget(t *testing.T) {
	s := ExpandedDefault()
	s.Window, s.MinimumSamples = 100, 50
	var f Finding
	vector := make(HashVector, 128)
	for i := range vector {
		vector[i] = ^uint64(0) - uint64(len(vector)-i)
	}
	for i := 0; i < s.Window; i++ {
		uri := "https://example.test/" + strings.Repeat("x", 7800) + fmt.Sprintf("/page/%d", i)
		p, e := BuildPageEvidence(uri, uri, Digest("harmless fixture"), vector, nil, true)
		if e != nil {
			t.Fatal(e)
		}
		p.Outgoing = append(HashVector(nil), vector...)
		p.OutgoingCount, p.VariableLinks = len(vector), len(vector)
		f, e = ObservePattern(f, fmt.Sprint(i), "example.test", int64(i+1), p, s)
		if e != nil {
			t.Fatal(e)
		}
	}
	raw, e := json.Marshal(f)
	if e != nil || len(raw) > 1<<20 || len(f.Observations) != s.Window {
		t.Fatal("supported observation window exceeds its durable record budget", len(raw), e)
	}
}

func TestPatternGrowthUsesHTTPOriginsRatherThanOnlyHostnames(t *testing.T) {
	for _, c := range []struct {
		link string
		want int
	}{
		{"https://example.test/page/2", 0},
		{"http://EXAMPLE.test/page/2", 1},
		{"http://example.test:80/page/2", 1},
		{"http://example.test:8080/page/2", 0},
	} {
		p, e := BuildPageEvidence("http://example.test/page/1", "", Digest("harmless"), HashVector{1, 2, 3}, []string{c.link}, true)
		if e != nil || p.OutgoingCount != c.want {
			t.Fatal(c.link, p.OutgoingCount, c.want, e)
		}
	}
}
