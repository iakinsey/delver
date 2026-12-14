package originfrontier

import "errors"

// A survey rank rotates families, then reuses the canonical-site/origin index
// inside each family. Work belongs to exactly one leaf; upper maps are lookups.
func surveyFamily(w Work) string {
	if w.SurveyFamily != "" {
		return "family:" + w.SurveyFamily
	}
	return "site:" + w.Site
}
func (c *Core) enableSurveyFamilies() {
	c.families = map[string]*Core{}
	c.familyPositions = map[string]int{}
	c.familyOrigins = map[string]map[string]int{}
}
func (c *Core) addSurveyFamily(w Work) (bool, error) {
	if w.ID == 0 || w.URL == "" || w.Origin == "" || w.Site == "" {
		return false, errors.New("invalid survey work")
	}
	if id, ok := c.urls[w.URL]; ok {
		old := c.entries[id].work
		part := c.families[surveyFamily(old)]
		added, e := part.Add(w)
		if e == nil {
			c.entries[id] = part.entries[id]
		}
		return added, e
	}
	if _, ok := c.entries[w.ID]; ok {
		return false, errors.New("work ID owns another URL")
	}
	family := surveyFamily(w)
	part := c.families[family]
	if part == nil {
		part = NewCore()
		c.families[family] = part
		c.familyPositions[family] = len(c.familyOrder)
		c.familyOrder = append(c.familyOrder, family)
	}
	added, e := part.Add(w)
	if e != nil {
		return false, e
	}
	c.entries[w.ID] = part.entries[w.ID]
	c.urls[w.URL] = w.ID
	if c.familyOrigins[w.Origin] == nil {
		c.familyOrigins[w.Origin] = map[string]int{}
	}
	c.familyOrigins[w.Origin][family]++
	return added, nil
}
func (c *Core) removeSurveyFamily(id uint64, temporary bool) (Work, bool) {
	entry := c.entries[id]
	if entry == nil {
		return Work{}, false
	}
	family := surveyFamily(entry.work)
	part := c.families[family]
	w, ok := part.remove(id, temporary)
	if !ok {
		return Work{}, false
	}
	delete(c.entries, id)
	delete(c.urls, w.URL)
	counts := c.familyOrigins[w.Origin]
	counts[family]--
	if counts[family] == 0 {
		delete(counts, family)
	}
	if len(counts) == 0 {
		delete(c.familyOrigins, w.Origin)
	}
	if part.Len() == 0 && !temporary {
		delete(c.families, family)
		i := c.familyPositions[family]
		last := len(c.familyOrder) - 1
		c.familyOrder[i] = c.familyOrder[last]
		c.familyPositions[c.familyOrder[i]] = i
		c.familyOrder = c.familyOrder[:last]
		delete(c.familyPositions, family)
	}
	return w, true
}
func (c *Core) surveyFamilyWindow(limit int, credits map[string]int, defaultCredit ...int) (out []Work, err error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("window must be 1–128")
	}
	turn := c.familyTurn
	defer func() {
		for _, w := range out {
			_, _ = c.families[surveyFamily(w)].Add(w)
			c.entries[w.ID] = c.families[surveyFamily(w)].entries[w.ID]
		}
	}()
	for len(out) < limit {
		found := false
		for visits := 0; visits < len(c.familyOrder); visits++ {
			family := c.familyOrder[turn%len(c.familyOrder)]
			turn++
			part := c.families[family]
			if part == nil || part.Len() == 0 {
				continue
			}
			rows, e := part.Peek(HostDiverse, 1, credits, defaultCredit...)
			if e != nil {
				return nil, e
			}
			if len(rows) == 0 {
				continue
			}
			part.remove(rows[0].ID, true)
			out = append(out, rows[0])
			found = true
			break
		}
		if !found {
			break
		}
	}
	return out, nil
}
func (c *Core) advanceSurveyFamily(w Work) {
	family := surveyFamily(w)
	if i, ok := c.familyPositions[family]; ok {
		c.familyTurn = i + 1
	}
	if part := c.families[family]; part != nil {
		part.Advance(HostDiverse, w)
	}
}
func (c *Core) surveyFamilyOriginIDs(origin string) []uint64 {
	var out []uint64
	for family := range c.familyOrigins[origin] {
		out = append(out, c.families[family].originIDs(origin)...)
	}
	return out
}
