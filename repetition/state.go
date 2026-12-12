package repetition

import "sort"

// These are the retained detector records shared by storage implementations.
// Their JSON field names and integer types are the existing durable format;
// they are not messages or interfaces between workers.
type Observation struct {
	URI       string `json:"uri"`
	Reason    string `json:"reason,omitempty"`
	Eligible  bool   `json:"eligible"`
	Event     string `json:"event"`
	Family    string `json:"family"`
	Timestamp int64  `json:"timestamp"`
	QueuedAt  int64  `json:"queued_at"`
}
type Evidence struct {
	Site string `json:"site"`
	Observation
}
type FamilyState struct {
	Bucket string `json:"bucket"`
	Family
	Prototype Profile    `json:"prototype"`
	Evidence  []Evidence `json:"evidence"`
}
type SiteState struct {
	Host
	Window   []Observation `json:"window"`
	LastLive int64         `json:"last_live"`
}
type PageState struct {
	Reason    string `json:"reason,omitempty"`
	LastLive  int64  `json:"last_live,omitempty"`
	ID        int64  `json:"id"`
	URI       string `json:"uri"`
	Site      string `json:"site"`
	Family    string `json:"family"`
	Event     string `json:"event"`
	Timestamp int64  `json:"timestamp"`
	QueuedAt  int64  `json:"queued_at"`
	Epoch     string `json:"epoch"`
}

// ObserveFamily updates the already selected family. Selection, site aggregate
// updates, routing, protection fences and delivery commits belong to its owner.
func ObserveFamily(f FamilyState, p Profile, epoch string, settings Settings) FamilyState {
	if f.Epoch != epoch {
		f.Evidence = nil
		f.Sites = 0
		f.Epoch = epoch
	}
	f.Evidence = append(f.Evidence, Evidence{p.Site, Observation{URI: p.URI, Event: p.Event, Family: f.ID, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt, Eligible: true}})
	RetainEvidence(&f, settings)
	return f
}

// RetainEvidence is the existing deterministic bounded-window calculation.
// Keeping it independent of a database avoids a second detector algorithm in
// the sharded resource.
func RetainEvidence(f *FamilyState, p Settings) {
	sort.SliceStable(f.Evidence, func(i, j int) bool {
		a, b := f.Evidence[i], f.Evidence[j]
		if a.Timestamp != b.Timestamp {
			return a.Timestamp < b.Timestamp
		}
		if a.QueuedAt != b.QueuedAt {
			return a.QueuedAt < b.QueuedAt
		}
		return a.Event < b.Event
	})
	perSite := map[string]int{}
	kept := make([]Evidence, 0, min(len(f.Evidence), p.FamilyWindow))
	for i := len(f.Evidence) - 1; i >= 0 && len(kept) < p.FamilyWindow; i-- {
		e := f.Evidence[i]
		if perSite[e.Site] >= p.SiteWindow {
			continue
		}
		perSite[e.Site]++
		kept = append(kept, e)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	f.Evidence = kept
	f.Observations = len(kept)
	f.SupportSites = len(perSite)
	f.Confirmed = f.SupportSites >= p.MinimumSites
}
