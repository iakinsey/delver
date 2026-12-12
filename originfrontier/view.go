package originfrontier

// Data copied between frontier owners and workers; no queue delivery state.
type Availability struct {
	DefaultCredit int
	Overrides     map[string]int
}
type View struct{ Work Work }
type Stats struct{ Pending, Origins, KnownHashes int }

func (c *Core) view(url string) *View {
	id, ok := c.urls[url]
	if !ok {
		return nil
	}
	return &View{Work: c.entries[id].work}
}
func (c *Core) stats() Stats {
	origins := len(c.origins)
	if c.classes != nil {
		origins = len(c.classes[0].origins)
		for name := range c.classes[1].origins {
			if _, found := c.classes[0].origins[name]; !found {
				origins++
			}
		}
	}
	return Stats{Pending: len(c.entries), Origins: origins, KnownHashes: c.known}
}
