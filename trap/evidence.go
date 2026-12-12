package trap

// Family is the detector's retained evidence, independent of its storage
// engine. Fingerprints, measurements and window order retain their wire format.
type Family struct {
	SitePatterns map[string][]uint64 `json:"site_patterns"`
	URLs         []uint64            `json:"urls"`
	ID           string              `json:"id"`
	Signature    []uint64            `json:"signature"`
	Observations []Measurement       `json:"observations"`
	Patterns     []uint64            `json:"patterns"`
	Destinations []string            `json:"destinations"`
}

type Measurement struct {
	CrossSiteLinks float64 `json:"cross_site_links"`
	FreshLinks     float64 `json:"fresh_links"`
	Site           string  `json:"site"`
	URI            string  `json:"uri"`
	Redundancy     float64 `json:"redundancy"`
	Novelty        float64 `json:"novelty"`
	Links          int     `json:"links"`
}
