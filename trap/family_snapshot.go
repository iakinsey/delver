package trap

// AdvanceFamilySnapshot prepares the existing detector update from immutable
// resident evidence. Copy only containers that AdvanceFamily can mutate; large
// unchanged fingerprint vectors remain shared. The returned state is immutable
// once published by its owning shard. No detector thresholds or ordering change.
func AdvanceFamilySnapshot(f Family, o Observation, p *Settings) FamilyAdvance {
	f.URLs = f.URLs[:len(f.URLs):len(f.URLs)]
	f.Patterns = f.Patterns[:len(f.Patterns):len(f.Patterns)]
	f.Destinations = f.Destinations[:len(f.Destinations):len(f.Destinations)]
	f.Observations = f.Observations[:len(f.Observations):len(f.Observations)]
	if f.SitePatterns != nil {
		patterns := make(map[string][]uint64, len(f.SitePatterns))
		for site, values := range f.SitePatterns {
			patterns[site] = values[:len(values):len(values)]
		}
		f.SitePatterns = patterns
	}
	return AdvanceFamily(f, o, p)
}
