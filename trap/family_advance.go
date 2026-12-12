package trap

type FamilyAdvance struct {
	Family                          Family
	FreshLinks, Redundancy, Novelty float64
	Qualified                       map[string]int
	Eligible                        map[string]bool
}

// AdvanceFamily updates caller-owned evidence without storage operations.
// The existing detector's window, novelty and eligibility calculations are
// shared by the legacy store and the sharded integration; no policy changes.
func AdvanceFamily(family Family, o Observation, p *Settings) FamilyAdvance {
	patterns := map[uint64]bool{}
	for _, v := range family.Patterns {
		patterns[v] = true
	}
	destinations := map[string]bool{}
	for _, v := range family.Destinations {
		destinations[v] = true
	}
	if family.SitePatterns == nil {
		family.SitePatterns = map[string][]uint64{}
	}
	localPatterns := map[uint64]bool{}
	for _, v := range family.SitePatterns[o.Site] {
		localPatterns[v] = true
	}
	repeat, newSites, newPatterns := 0, 0, 0
	for _, v := range o.Patterns {
		if patterns[v] {
			repeat++
		}
		if !localPatterns[v] {
			newPatterns++
		}
		if !localPatterns[v] {
			family.SitePatterns[o.Site] = append(family.SitePatterns[o.Site], v)
		}
		if !patterns[v] {
			family.Patterns = append(family.Patterns, v)
		}
		localPatterns[v] = true
		patterns[v] = true
	}
	for _, v := range o.Destinations {
		if !destinations[v] {
			newSites++
			family.Destinations = append(family.Destinations, v)
		}
		destinations[v] = true
	}
	if n := len(family.SitePatterns[o.Site]); n > 4096 {
		family.SitePatterns[o.Site] = family.SitePatterns[o.Site][n-4096:]
	}
	redundancy := float64(repeat) / float64(max(1, len(o.Patterns)))
	novelty := float64(newSites+newPatterns) / float64(max(1, len(o.Targets)+len(o.Patterns)))
	urls := map[uint64]bool{}
	for _, v := range family.URLs {
		urls[v] = true
	}
	fresh := 0
	for _, v := range o.Targets {
		if !urls[v] {
			fresh++
			urls[v] = true
			family.URLs = append(family.URLs, v)
		}
	}
	freshLinks := float64(fresh) / float64(max(1, len(o.Targets)))
	if len(family.URLs) > 4096 {
		family.URLs = family.URLs[len(family.URLs)-4096:]
	}

	measurement := Measurement{CrossSiteLinks: o.CrossSiteLinks, Site: o.Site, URI: o.URI, Redundancy: redundancy, Novelty: novelty, Links: o.Links, FreshLinks: freshLinks}
	family.Observations = append(family.Observations, measurement)
	// Cap both per-site and family samples, retaining newest observations.
	counts := map[string]int{}
	kept := []Measurement{}
	for n := len(family.Observations) - 1; n >= 0 && len(kept) < p.FamilyWindow; n-- {
		v := family.Observations[n]
		if counts[v.Site] >= p.SiteWindow {
			continue
		}
		counts[v.Site]++
		kept = append(kept, v)
	}
	for a, b := 0, len(kept)-1; a < b; a, b = a+1, b-1 {
		kept[a], kept[b] = kept[b], kept[a]
	}
	family.Observations = kept
	for key := range family.SitePatterns {
		if counts[key] == 0 {
			delete(family.SitePatterns, key)
		}
	}
	// Bounded history for novelty, independent of hostname spelling/order.
	if n := len(family.Patterns); n > 4096 {
		family.Patterns = family.Patterns[n-4096:]
	}
	if n := len(family.Destinations); n > 4096 {
		family.Destinations = family.Destinations[n-4096:]
	}
	qualified := map[string]int{}
	eligibleSites := map[string]bool{}
	for _, v := range kept {
		if v.Redundancy >= p.Redundancy && v.Novelty <= p.Novelty && v.Links >= p.MinimumLinks && v.FreshLinks >= p.FreshLinks && v.CrossSiteLinks >= p.CrossSiteLinks {
			qualified[v.Site]++
		} else {
			qualified[v.Site] = 0
			delete(eligibleSites, v.Site)
		}
		if qualified[v.Site] >= 2*p.MinimumSamples {
			eligibleSites[v.Site] = true
		}
	}
	return FamilyAdvance{family, freshLinks, redundancy, novelty, qualified, eligibleSites}
}
