package originfrontier

import (
	"errors"
	"github.com/iakinsey/delver/trap"
)

// Survey streams partition the existing resident index, exactly as retry and
// repeated classes do. The parent's maps refer to the child's work item; no
// second payload, worker, durable queue or URL-history scan is introduced.
func surveyClass(w Work) int { return max(0, min(3, w.SurveyPriority)) }
func (c *Core) enableSurvey() error {
	if c.classes != nil {
		for _, part := range c.classes {
			if e := part.enableSurvey(); e != nil {
				return e
			}
		}
		return nil
	}
	if c.survey != nil {
		return nil
	}
	rows := c.Snapshot()
	c.survey = &[4]*Core{NewCore(), NewCore(), NewCore(), NewCore()}
	for _, part := range c.survey {
		part.enableSurveyFamilies()
	}
	c.entries = make(map[uint64]*workItem, len(rows))
	c.urls = make(map[string]uint64, len(rows))
	c.origins = map[string]*origin{}
	c.sites = map[string][]*origin{}
	c.siteOrder = nil
	c.siteOffsets = map[string]int{}
	c.originTurn = map[string]int{}
	for k := range c.ready {
		c.ready[k] = originHeap{kind: k, scores: c.scores}
	}
	for _, w := range rows {
		if _, e := c.addSurvey(w); e != nil {
			return e
		}
	}
	return nil
}
func (c *Core) addSurvey(w Work) (bool, error) {
	if id, ok := c.urls[w.URL]; ok {
		old := c.entries[id].work
		part := c.survey[surveyClass(old)]
		added, e := part.Add(w)
		if e == nil {
			c.entries[id] = part.entries[id]
		}
		return added, e
	}
	if _, ok := c.entries[w.ID]; ok {
		return false, errors.New("work ID owns another URL")
	}
	part := c.survey[surveyClass(w)]
	added, e := part.Add(w)
	if e != nil {
		return false, e
	}
	c.entries[w.ID] = part.entries[w.ID]
	c.urls[w.URL] = w.ID
	return added, nil
}
func (c *Core) surveyWindow(strategy Strategy, limit int, credits map[string]int, commit bool, defaultCredit ...int) ([]Work, error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("window must be 1–128")
	}
	turn := c.surveyTurn
	var out []Work
	// Each bounded peek temporarily removes selected heads only in its child,
	// then restores them after the entire window, retaining ordinary tie order.
	defer func() {
		for _, w := range out {
			_, _ = c.survey[surveyClass(w)].Add(w)
			c.entries[w.ID] = c.survey[surveyClass(w)].entries[w.ID]
		}
	}()
	for len(out) < limit {
		investigate := strategy != trapSurveyExplore
		if strategy == TrapSurvey {
			investigate = trapSurveyTurn(turn, c.surveyExploration)
		}
		order := []int{3, 2, 1, 0}
		if !investigate {
			order = []int{0, 3, 2, 1}
		}
		found := false
		for _, kind := range order {
			rows, e := c.survey[kind].Peek(HostDiverse, 1, credits, defaultCredit...)
			if e != nil {
				return nil, e
			}
			if len(rows) == 0 {
				continue
			}
			w := rows[0]
			c.survey[kind].remove(w.ID, true)
			out = append(out, w)
			found = true
			break
		}
		if !found {
			break
		}
		turn++
	}
	if commit {
		c.surveyTurn = turn
	}
	return out, nil
}
func (c *Core) SetSurveyPriority(id uint64, priority int) error {
	e := c.entries[id]
	if e == nil {
		return nil
	}
	w := e.work
	return c.SetSurveyClassification(id, priority, w.SurveyFamily)
}
func (c *Core) SetSurveyClassification(id uint64, priority int, family string) error {
	e := c.entries[id]
	if e == nil {
		return nil
	}
	w := e.work
	if w.SurveyPriority == priority && w.SurveyFamily == family {
		return nil
	}
	c.Remove(id)
	w.SurveyPriority = priority
	w.SurveyFamily = family
	_, err := c.Add(w)
	return err
}
func (c *Core) surveyOriginIDs(origin string) []uint64 {
	var out []uint64
	for _, part := range c.survey {
		out = append(out, part.originIDs(origin)...)
	}
	return out
}

func trapSurveyTurn(turn uint64, share int) bool {
	if share == 0 {
		share = 30
	}
	return trap.SurveyInvestigation(turn, share)
}
func setCoreSurveyShare(c *Core, share int) {
	c.surveyExploration = share
	if c.classes != nil {
		for _, part := range c.classes {
			setCoreSurveyShare(part, share)
		}
	}
}
