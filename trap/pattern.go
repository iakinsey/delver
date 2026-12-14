package trap

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/iakinsey/delver/site"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// ExpandedSettings is versioned independently from the original cross-site
// detector. Its zero value leaves existing crawl definitions unchanged.
type ExpandedSettings struct {
	Version           int     `json:"version"`
	Enabled           bool    `json:"enabled"`
	URLExpansion      bool    `json:"url_expansion"`
	ContentVariants   bool    `json:"content_variants"`
	Ancestry          bool    `json:"ancestry"`
	Navigation        bool    `json:"navigation"`
	Distribution      bool    `json:"distribution"`
	Window            int     `json:"window"`
	MinimumSamples    int     `json:"minimum_samples"`
	ContentSimilarity float64 `json:"content_similarity"`
	Redundancy        float64 `json:"redundancy"`
	NewURLFraction    float64 `json:"new_url_fraction"`
	MaximumNovelty    float64 `json:"maximum_novelty"`
}

func ExpandedDefault() ExpandedSettings {
	return ExpandedSettings{Version: 1, Enabled: true, URLExpansion: true, ContentVariants: true, Ancestry: true, Navigation: true, Distribution: true, Window: 20, MinimumSamples: 5, ContentSimilarity: .95, Redundancy: .9, MaximumNovelty: .1, NewURLFraction: .5}
}
func (s ExpandedSettings) Validate() error {
	if s == (ExpandedSettings{}) {
		return nil
	}
	if s.Version != 1 || s.Window < 4 || s.Window > 100 || s.MinimumSamples < 2 || s.MinimumSamples*2 > s.Window || !finiteFraction(s.ContentSimilarity, .5, 1) || !finiteFraction(s.Redundancy, .5, 1) || !finiteFraction(s.MaximumNovelty, 0, .5) || !finiteFraction(s.NewURLFraction, 0, 1) {
		return fmt.Errorf("invalid expanded trap detector version, windows or thresholds")
	}
	return nil
}
func finiteFraction(v, lo, hi float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= lo && v <= hi
}

type SurveySettings struct {
	PatternBudget      int `json:"pattern_budget"`
	SiteBudget         int `json:"site_budget"`
	FamilyBudget       int `json:"family_budget"`
	FamilySites        int `json:"family_sites"`
	ExplorationPercent int `json:"exploration_percent"`
	NoNewEvidence      int `json:"no_new_evidence"`
}

// Accounting is rewritten atomically with a bounded owner transaction. Limit
// retained receipt identities and member names so every accepted setting fits
// the 512 KiB scope-record limit, even when no requests have completed yet.
const MaximumSurveyBudget = 4096
const MaximumSurveyFamilySites = 256

func SurveyDefault() SurveySettings { return SurveySettings{20, 40, 100, 20, 30, 10} }
func (s SurveySettings) Effective() SurveySettings {
	if s == (SurveySettings{}) {
		return SurveyDefault()
	}
	return s
}
func (s SurveySettings) Validate() error {
	s = s.Effective()
	if s.PatternBudget < 1 || s.PatternBudget > MaximumSurveyBudget || s.SiteBudget < s.PatternBudget || s.SiteBudget > MaximumSurveyBudget || s.FamilyBudget < s.PatternBudget || s.FamilyBudget > MaximumSurveyBudget || s.FamilySites < 1 || s.FamilySites > MaximumSurveyFamilySites || s.ExplorationPercent < 1 || s.ExplorationPercent > 99 || s.NoNewEvidence < 1 || s.NoNewEvidence > 1000 {
		return fmt.Errorf("invalid trap survey budgets or exploration share")
	}
	return nil
}

// URLShape describes an exact origin-local path/query family. Values are never
// removed from request URLs; this representation is for observations only.
type URLShape struct {
	Pattern   string `json:"pattern"`
	Depth     int    `json:"depth"`
	Recursive int    `json:"recursive"`
	Variable  bool   `json:"variable"`
	Calendar  bool   `json:"calendar"`
	QueryKeys int    `json:"query_keys"`
}

func Shape(raw string) (URLShape, error) {
	if len(raw) > 8192 {
		return URLShape{}, fmt.Errorf("trap URL exceeds observation limit")
	}
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return URLShape{}, fmt.Errorf("HTTP URL required")
	}
	segments := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if u.Path == "" || u.Path == "/" {
		segments = nil
	}
	s := URLShape{Depth: len(segments)}
	parts := make([]string, 0, len(segments))
	runs := map[string]int{}
	for _, p := range segments {
		unescaped, e := url.PathUnescape(p)
		if e != nil {
			return s, e
		}
		runs[unescaped]++
		if runs[unescaped] > s.Recursive {
			s.Recursive = runs[unescaped]
		}
		if integer(unescaped) {
			parts = append(parts, "{number}")
			s.Variable = true
		} else {
			parts = append(parts, p)
		}
	}
	// Repeated path blocks share a scope, rather than one scope per depth.
	for width := 1; width*2 <= len(parts); width++ {
		start := len(parts) - 2*width
		if strings.Join(parts[start:start+width], "/") == strings.Join(parts[start+width:], "/") {
			for start >= width && strings.Join(parts[start-width:start], "/") == strings.Join(parts[start:start+width], "/") {
				start -= width
			}
			parts = append(append([]string{}, parts[:start]...), append(parts[start:start+width], "{repeat}")...)
			break
		}
	}
	keys := make([]string, 0, len(u.Query()))
	for k := range u.Query() {
		keys = append(keys, url.QueryEscape(k))
	}
	sort.Strings(keys)
	s.QueryKeys = len(keys)
	s.Variable = s.Variable || len(keys) > 0
	s.Pattern = "/" + strings.Join(parts, "/")
	if len(keys) > 0 {
		s.Pattern += "?" + strings.Join(keys, "&")
	}
	// Three adjacent numeric calendar components, not a hostname/date keyword.
	for i := 0; i+2 < len(segments); i++ {
		y, _ := strconv.Atoi(segments[i])
		m, _ := strconv.Atoi(segments[i+1])
		d, _ := strconv.Atoi(segments[i+2])
		if y >= 1900 && y <= 2200 && m >= 1 && m <= 12 && d >= 1 && d <= 31 {
			s.Calendar = true
		}
	}
	return s, nil
}
func integer(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
func Digest(raw string) string { h := sha256.Sum256([]byte(raw)); return hex.EncodeToString(h[:]) }

// PageEvidence contains only bounded derived measurements. No text, excerpts,
// token sequences or plaintext n-grams are retained.
type PageEvidence struct {
	SourceSite       string     `json:"source_site,omitempty"`
	SourceHash       string     `json:"source_hash,omitempty"`
	Family           string     `json:"family,omitempty"`
	Version          int        `json:"version"`
	URI              string     `json:"uri"`
	Source           string     `json:"source,omitempty"`
	Shape            URLShape   `json:"shape"`
	Content          HashVector `json:"content,omitempty"`
	ContentDigest    string     `json:"content_digest,omitempty"`
	ContentAvailable bool       `json:"content_available"`
	Outgoing         HashVector `json:"outgoing,omitempty"`
	OutgoingCount    int        `json:"outgoing_count"`
	VariableLinks    int        `json:"variable_links"`
	RecursiveLinks   int        `json:"recursive_links"`
	SelfLinks        int        `json:"self_links"`
	Coverage         string     `json:"coverage"`
}

func (p PageEvidence) Validate() error {
	if p.Version != 1 || len(p.URI) > 8192 || len(p.Source) > 8192 || len(p.Shape.Pattern) > 8192 || len(p.Content) > 128 || len(p.Outgoing) > 128 || p.OutgoingCount < 0 || p.OutgoingCount > 10000 || len(p.ContentDigest) > 64 {
		return fmt.Errorf("invalid bounded trap evidence")
	}
	for _, value := range []struct {
		raw   string
		bytes int
	}{{p.ContentDigest, 32}, {p.SourceHash, 32}, {p.Family, 12}} {
		if value.raw != "" {
			decoded, e := hex.DecodeString(value.raw)
			if e != nil || len(decoded) != value.bytes {
				return fmt.Errorf("invalid trap evidence fingerprint")
			}
		}
	}
	switch p.Coverage {
	case "available", "content_unavailable", "exact_content_only", "text_limit", "outgoing_limit", "insufficient_text":
	default:
		return fmt.Errorf("unsupported trap evidence coverage")
	}
	if p.Source != "" {
		if _, e := Shape(p.Source); e != nil || p.SourceSite != site.Key(p.Source) || p.SourceHash != Digest(p.Source) {
			return fmt.Errorf("invalid trap evidence source")
		}
	} else if p.SourceSite != "" || p.SourceHash != "" {
		return fmt.Errorf("trap evidence source identity without source")
	}
	if p.VariableLinks < 0 || p.VariableLinks > p.OutgoingCount || p.RecursiveLinks < 0 || p.RecursiveLinks > p.OutgoingCount || p.SelfLinks < 0 || p.SelfLinks > p.OutgoingCount {
		return fmt.Errorf("invalid trap evidence link counts")
	}
	shape, e := Shape(p.URI)
	if e != nil {
		return e
	}
	if shape != p.Shape {
		return fmt.Errorf("trap evidence URL shape mismatch")
	}
	return nil
}
func BuildPageEvidence(uri, source, contentDigest string, fingerprint HashVector, links []string, available bool) (PageEvidence, error) {
	shape, e := Shape(uri)
	if e != nil {
		return PageEvidence{}, e
	}
	p := PageEvidence{Version: 1, URI: uri, Shape: shape, ContentAvailable: available, ContentDigest: contentDigest, Coverage: "available"}
	if len(source) <= 8192 {
		if _, e := Shape(source); e == nil {
			p.Source = source
			p.SourceSite = site.Key(source)
			p.SourceHash = Digest(source)
		}
	}
	if len(fingerprint) > 0 && len(fingerprint) <= 128 {
		p.Content = append(HashVector(nil), fingerprint...)
	}
	if !available {
		p.Coverage = "content_unavailable"
	}
	if len(links) > 10000 {
		p.Coverage = "outgoing_limit"
		links = links[:10000]
	}
	u, _ := url.Parse(uri)
	seen := map[uint64]bool{}
	for _, raw := range links {
		v, err := url.Parse(raw)
		if err != nil {
			continue
		}
		v = u.ResolveReference(v)
		if !sameHTTPOrigin(v, u) {
			continue
		}
		s, err := Shape(v.String())
		if err != nil {
			continue
		}
		if seen[hash(v.String())] {
			continue
		}
		p.OutgoingCount++
		if s.Variable {
			p.VariableLinks++
		}
		if s.Recursive >= 3 {
			p.RecursiveLinks++
		}
		if v.String() == uri {
			p.SelfLinks++
		}
		if len(seen) < 128 {
			seen[hash(v.String())] = true
		} else {
			p.Coverage = "outgoing_limit"
		}
	}
	for k := range seen {
		p.Outgoing = append(p.Outgoing, k)
	}
	sort.Slice(p.Outgoing, func(i, j int) bool { return p.Outgoing[i] < p.Outgoing[j] })
	return p, p.Validate()
}

func sameHTTPOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

type Signal struct {
	Met         bool    `json:"met"`
	Group       string  `json:"group"`
	Mechanism   string  `json:"mechanism"`
	Value       float64 `json:"value"`
	Threshold   float64 `json:"threshold"`
	Samples     int     `json:"samples"`
	Windows     int     `json:"windows"`
	Enforceable bool    `json:"enforceable"`
}
type Transition struct {
	At     int64  `json:"at"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}
type PatternSample struct {
	URLLinkHash uint64       `json:"url_link_hash"`
	Identity    string       `json:"identity"`
	At          int64        `json:"at"`
	URLHash     string       `json:"url_hash"`
	Evidence    PageEvidence `json:"evidence"`
}
type Finding struct {
	Survey       *SurveySummary   `json:"survey,omitempty"`
	Reported     bool             `json:"reported,omitempty"`
	Gateway      *GatewayCluster  `json:"gateway,omitempty"`
	Examples     []string         `json:"examples,omitempty"`
	Family       string           `json:"family,omitempty"`
	ID           string           `json:"id"`
	Site         string           `json:"site"`
	Origin       string           `json:"origin"`
	Pattern      string           `json:"pattern"`
	Version      int              `json:"version"`
	Status       string           `json:"status"`
	Reason       string           `json:"reason"`
	First        int64            `json:"first"`
	Latest       int64            `json:"latest"`
	Signals      []Signal         `json:"signals"`
	Samples      int              `json:"samples"`
	Coverage     string           `json:"coverage"`
	Settings     ExpandedSettings `json:"settings"`
	Transitions  []Transition     `json:"transitions"`
	Observations []PatternSample  `json:"observations,omitempty"`
	Exempt       bool             `json:"exempt"`
}

// Summary contains counters only. Durable delivery identities stay in the
// owning frontier and are never copied into report projections.
type SurveySummary struct {
	Epoch            string `json:"epoch,omitempty"`
	FamilyUsed       *int   `json:"family_used,omitempty"`
	FamilySites      *int   `json:"family_sites,omitempty"`
	Status           string `json:"status"`
	Reason           string `json:"reason,omitempty"`
	PatternUsed      int    `json:"pattern_used"`
	PatternLimit     int    `json:"pattern_limit"`
	SiteUsed         int    `json:"site_used"`
	SiteLimit        int    `json:"site_limit"`
	FamilyLimit      int    `json:"family_limit"`
	FamilySitesLimit int    `json:"family_sites_limit"`
	Outstanding      int    `json:"outstanding"`
	NoNew            int    `json:"no_new"`
}

func FindingID(origin, pattern string) string { return Digest(origin + "\x00" + pattern) }

// ObservePattern is deterministic and storage-independent. The caller commits
// the finding and its delivery receipt together. Both independent windows must
// satisfy each enforcing signal; overlapping comparisons do not count twice.
func ObservePattern(previous Finding, identity, canonical string, at int64, p PageEvidence, s ExpandedSettings) (Finding, error) {
	if err := s.Validate(); err != nil {
		return previous, err
	}
	if err := p.Validate(); err != nil {
		return previous, err
	}
	if s.Version != 1 {
		return previous, fmt.Errorf("expanded detector version required")
	}
	if identity == "" || len(identity) > 256 {
		return previous, fmt.Errorf("delivery identity required")
	}
	u, _ := url.Parse(p.URI)
	origin := u.Scheme + "://" + u.Host
	f := previous
	if f.ID == "" {
		f = Finding{ID: FindingID(origin, p.Shape.Pattern), Site: canonical, Origin: origin, Pattern: p.Shape.Pattern, Version: 1, First: at, Status: "inconclusive"}
	}
	if f.ID != FindingID(origin, p.Shape.Pattern) || f.Site != canonical {
		return previous, fmt.Errorf("trap finding scope mismatch")
	}
	for _, old := range f.Observations {
		if old.Identity == identity {
			return previous, nil
		}
	}
	if at < f.Latest {
		return previous, nil
	} // historical replay cannot replace live evidence
	// Never retain a caller's backing slice: failed transactions must not mutate
	// the preceding durable state, and readers may still hold that state.
	if len(p.URI) <= 1024 {
		known := false
		for _, u := range f.Examples {
			if u == p.URI {
				known = true
			}
		}
		if !known && len(f.Examples) < 8 {
			f.Examples = append(append([]string(nil), f.Examples...), p.URI)
		}
	}
	slim := p
	slim.URI = ""
	slim.Source = ""
	slim.Shape.Pattern = ""
	f.Observations = append(append([]PatternSample(nil), f.Observations...), PatternSample{Identity: identity, At: at, URLHash: Digest(p.URI), URLLinkHash: hash(p.URI), Evidence: slim})
	if len(f.Observations) > s.Window {
		f.Observations = f.Observations[len(f.Observations)-s.Window:]
	}
	if p.Family != "" {
		f.Family = p.Family
	}
	f.Latest = at
	f.Samples = len(f.Observations)
	f.Coverage = p.Coverage
	f.Settings = s
	return ReevaluatePattern(f, s, at)
}

// ReevaluatePattern applies current thresholds to the retained window without
// counting another page, spending a probe, or changing observation identities.
func ReevaluatePattern(f Finding, s ExpandedSettings, at int64) (Finding, error) {
	if e := s.Validate(); e != nil {
		return f, e
	}
	if s.Version != 1 {
		return f, fmt.Errorf("expanded detector version required")
	}
	if len(f.Observations) > s.Window {
		f.Observations = append([]PatternSample(nil), f.Observations[len(f.Observations)-s.Window:]...)
	}
	f.Samples = len(f.Observations)
	f.Settings = s
	f.Signals = nil
	n := s.MinimumSamples
	status, reason := "inconclusive", "insufficient_windows"
	if len(f.Observations) >= n {
		windows := 1
		a := f.Observations[len(f.Observations)-n:]
		b := a
		if len(f.Observations) >= 2*n {
			windows = 2
			a = f.Observations[len(f.Observations)-2*n : len(f.Observations)-n]
		}

		contentA, growthA, noveltyA, cycleA, ancestryA, exactA, exactAncestorA := windowMeasures(a, s)
		contentB, growthB, noveltyB, cycleB, ancestryB, exactB, exactAncestorB := windowMeasures(b, s)
		add := func(group, mechanism string, v, threshold float64, ok bool) {
			if ok {
				f.Signals = append(f.Signals, Signal{Met: true, Group: group, Mechanism: mechanism, Value: v, Threshold: threshold, Samples: windows * n, Windows: windows, Enforceable: true})
			}
		}
		if s.ContentVariants && contentA >= s.Redundancy && contentB >= s.Redundancy {
			f.Signals = append(f.Signals, Signal{Group: "content_redundancy", Mechanism: "near_content_variants", Value: math.Min(contentA, contentB), Threshold: s.Redundancy, Samples: windows * n, Windows: windows, Met: true, Enforceable: false})
		}
		add("content_redundancy", "content_equivalent_variants", math.Min(exactA, exactB), s.Redundancy, s.ContentVariants && exactA >= s.Redundancy && exactB >= s.Redundancy)
		if s.Ancestry && ancestryA >= s.Redundancy && ancestryB >= s.Redundancy {
			f.Signals = append(f.Signals, Signal{Group: "content_redundancy", Mechanism: "near_repeated_ancestry", Value: math.Min(ancestryA, ancestryB), Threshold: s.Redundancy, Samples: windows * n, Windows: windows, Met: true, Enforceable: false})
		}
		add("content_redundancy", "repeated_ancestry", math.Min(exactAncestorA, exactAncestorB), s.Redundancy, s.Ancestry && exactAncestorA >= s.Redundancy && exactAncestorB >= s.Redundancy)
		add("url_generation", "expanding_url_patterns", math.Min(growthA, growthB), s.Redundancy, s.URLExpansion && growthA >= s.Redundancy && growthB >= s.Redundancy)
		if s.Navigation && cycleA >= s.Redundancy && cycleB >= s.Redundancy {
			f.Signals = append(f.Signals, Signal{Met: true, Group: "navigation_topology", Mechanism: "navigation_cycle", Value: math.Min(cycleA, cycleB), Threshold: s.Redundancy, Samples: windows * n, Windows: windows, Enforceable: false})
		}
		// Low yield supports a classification; absence of links is not evidence.
		add("discovery_yield", "low_destination_novelty", math.Max(noveltyA, noveltyB), s.MaximumNovelty, noveltyA >= 0 && noveltyB >= 0 && noveltyA <= s.MaximumNovelty && noveltyB <= s.MaximumNovelty)
		if s.Distribution && growthA >= s.Redundancy && growthB >= s.Redundancy {
			f.Signals = append(f.Signals, Signal{Group: "content_variation", Mechanism: "distribution_anomaly", Value: 1 - math.Max(contentA, contentB), Threshold: .8, Samples: windows * n, Windows: windows, Enforceable: false, Met: contentA <= .2 && contentB <= .2})
		}
		groups := map[string]bool{}
		for _, v := range f.Signals {
			if v.Enforceable && v.Met {
				groups[v.Group] = true
			}
		}
		// Redundancy plus low yield alone is insufficient: mirrors and terminal
		// pages can legitimately share content and outgoing destinations.
		if windows == 2 && len(groups) >= 2 && (groups["url_generation"] || groups["navigation_topology"]) && groups["content_redundancy"] {
			status = "confirmed"
			reason = "independent_signals_in_two_windows"
		} else if len(groups) > 0 {
			status = "suspected"
			reason = "insufficient_independent_evidence"
			if windows < 2 {
				reason = "insufficient_windows"
			}
		} else {
			status = "inconclusive"
			reason = "insufficient_independent_evidence"
		}
	}
	if status == "confirmed" && f.Status == "suppressed" {
		status = "suppressed"
	}
	if !s.Enabled {
		status = "inconclusive"
		reason = "detector_disabled"
	}
	if f.Exempt {
		status = "exempt"
		reason = "operator_exemption"
	}
	if f.Status != status || f.Reason != reason {
		f.Transitions = append(append([]Transition(nil), f.Transitions...), Transition{at, status, reason})
		if len(f.Transitions) > 16 {
			f.Transitions = f.Transitions[len(f.Transitions)-16:]
		}
	}
	f.Status = status
	f.Reason = reason
	return f, nil
}
func windowMeasures(samples []PatternSample, s ExpandedSettings) (redundancy, growth, novelty, cycle, ancestry, exact, exactAncestor float64) {
	seen := map[string]bool{}
	observedURLs := map[uint64]bool{}
	for _, sample := range samples {
		if sample.URLLinkHash != 0 {
			observedURLs[sample.URLLinkHash] = true
		}
	}
	destinations := map[uint64]bool{}
	newLinks, totalLinks := 0, 0
	repeated, comparable, exactRepeated := 0, 0, 0
	ancestryCompared, ancestryRepeated, exactAncestorRepeated := 0, 0, 0
	for i, o := range samples {
		p := o.Evidence
		if i > 0 && p.ContentAvailable {
			for _, earlier := range samples[:i] {
				e := earlier.Evidence
				if !e.ContentAvailable {
					continue
				}
				comparable++
				if p.ContentDigest != "" && p.ContentDigest == e.ContentDigest {
					exactRepeated++
				}
				if p.ContentDigest != "" && p.ContentDigest == e.ContentDigest || FingerprintSimilarity(p.Content, e.Content) >= s.ContentSimilarity {
					repeated++
				}
				break
			}
		}
		if p.SourceHash != "" && p.ContentAvailable {
			for _, earlier := range samples[:i] {
				if earlier.URLHash == p.SourceHash && earlier.Evidence.ContentAvailable {
					ancestryCompared++
					if p.ContentDigest != "" && p.ContentDigest == earlier.Evidence.ContentDigest {
						exactAncestorRepeated++
					}
					if p.ContentDigest != "" && p.ContentDigest == earlier.Evidence.ContentDigest || FingerprintSimilarity(p.Content, earlier.Evidence.Content) >= s.ContentSimilarity {
						ancestryRepeated++
					}
					break
				}
			}
		}
		fresh := 0
		for _, target := range p.Outgoing {
			if !destinations[target] {
				fresh++
			}
		}
		freshFraction := float64(0)
		if len(p.Outgoing) > 0 {
			freshFraction = float64(fresh) / float64(len(p.Outgoing))
		}
		if (p.Coverage == "available" || p.Coverage == "exact_content_only") && freshFraction >= s.NewURLFraction && fresh > 0 && (p.Shape.Recursive >= 3 || p.Shape.Variable && p.OutgoingCount >= 4 && float64(p.VariableLinks)/float64(p.OutgoingCount) >= s.Redundancy) {
			growth++
		}
		if len(observedURLs) >= 3 && len(p.Outgoing) > 0 {
			returning := 0
			for _, target := range p.Outgoing {
				if observedURLs[target] {
					returning++
				}
			}
			if float64(returning)/float64(len(p.Outgoing)) >= s.Redundancy {
				cycle++
			}
		}
		for _, d := range p.Outgoing {
			totalLinks++
			if !destinations[d] {
				newLinks++
				destinations[d] = true
			}
		}
		seen[o.URLHash] = true
	}
	if comparable > 0 {
		redundancy = float64(repeated) / float64(comparable)
		exact = float64(exactRepeated) / float64(comparable)
	}
	if ancestryCompared >= s.MinimumSamples-1 {
		ancestry = float64(ancestryRepeated) / float64(ancestryCompared)
		exactAncestor = float64(exactAncestorRepeated) / float64(ancestryCompared)
	}
	// A revisit of the same URL is not a growing URL family.
	if len(seen) < len(samples) {
		growth = 0
	}
	growth /= float64(len(samples))
	cycle /= float64(len(samples))
	novelty = -1
	if totalLinks > 0 {
		novelty = float64(newLinks) / float64(totalLinks)
	}
	return
}

// FingerprintSimilarity compares the existing sorted bottom-k text sketches.
func FingerprintSimilarity(a, b []uint64) float64 {
	i, j, n, shared := 0, 0, 0, 0
	for (i < len(a) || j < len(b)) && n < 128 {
		n++
		if i < len(a) && j < len(b) && a[i] == b[j] {
			shared++
			i++
			j++
		} else if j >= len(b) || i < len(a) && a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	if n == 0 {
		return 0
	}
	return float64(shared) / float64(n)
}

// SurveyPriority counts independent measured groups, capped at three ranks.
// Distribution anomalies are deliberately excluded from enforcement and rank.
func (f Finding) SurveyPriority() int {
	if f.Exempt {
		return 0
	}
	groups := map[string]bool{}
	for _, s := range f.Signals {
		if s.Enforceable && s.Met {
			groups[s.Group] = true
		}
	}
	return min(3, len(groups))
}
