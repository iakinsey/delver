package trap

import "time"

// Decision is compact classification metadata shared by frontier owners and
// report projections. It contains no page bodies or plaintext fingerprints.
type Decision struct {
	Gateway        *GatewayCluster `json:"gateway,omitempty"`
	CrossSiteLinks float64         `json:"cross_site_links"`
	FreshLinks     float64         `json:"fresh_links"`
	Site           string          `json:"site"`
	Family         string          `json:"family"`
	At             time.Time       `json:"at"`
	Samples        int             `json:"samples"`
	Sites          int             `json:"sites"`
	Similarity     float64         `json:"similarity"`
	Redundancy     float64         `json:"redundancy"`
	Novelty        float64         `json:"novelty"`
	Reason         string          `json:"reason"`
	Settings       Settings        `json:"settings"`
}

type GatewayCluster struct {
	Destination     string   `json:"destination"`
	Representatives []string `json:"representatives"`
	Members         int      `json:"members"`
	Suppressed      int      `json:"suppressed_members"`
}
