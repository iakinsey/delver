package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/cockroachdb/pebble/v2"
	radix "github.com/hashicorp/go-immutable-radix"
	"github.com/iakinsey/delver/trap"
)

type spinePatternGroup struct {
	Family         string
	PriorityLoaded bool
	SurveyHeld     bool
	Priority       int
	Breadth, Depth *spineOrderTree
	Held           bool
}

func patternHoldKey(origin, pattern string) []byte { return []byte(origin + "\x00" + pattern) }
func patternGroupTree(o spineOrigin, depth bool) *spineOrderTree {
	if o.Patterns == nil {
		if depth {
			return o.Depth
		}
		return o.Breadth
	}
	if depth {
		return o.EligibleDepth
	}
	return o.EligibleBreadth
}
func changePatternHeads(o spineOrigin, g spinePatternGroup, remove bool) spineOrigin {
	if g.Held && !o.PatternDisabled || g.SurveyHeld && o.SurveyMode {
		return o
	}
	for class := 0; class < priorityClassCount; class++ {
		if head := g.Breadth.firstClass(class); head != nil {
			if remove {
				o.SurveyHeads[g.Priority] = o.SurveyHeads[g.Priority].remove(spineOrder(*head, false))
			} else {
				o.SurveyHeads[g.Priority] = o.SurveyHeads[g.Priority].insert(spineOrder(*head, false), head)
			}
			if remove {
				o.EligibleBreadth = o.EligibleBreadth.remove(spineOrder(*head, false))
			} else {
				o.EligibleBreadth = o.EligibleBreadth.insert(spineOrder(*head, false), head)
			}
		}
		if head := g.Depth.firstClass(class); head != nil {
			if remove {
				o.EligibleDepth = o.EligibleDepth.remove(spineOrder(*head, true))
			} else {
				o.EligibleDepth = o.EligibleDepth.insert(spineOrder(*head, true), head)
			}
		}
	}
	return o
}
func initializePatternGroups(o spineOrigin) spineOrigin {
	if o.Patterns != nil {
		return o
	}
	o.Patterns = radix.New()
	o.EligibleBreadth = newSpineOrderTree()
	o.EligibleDepth = newSpineOrderTree()
	for i := range o.SurveyHeads {
		o.SurveyHeads[i] = newSpineOrderTree()
	}
	if o.Breadth.Len() > 0 {
		g := spinePatternGroup{Breadth: o.Breadth, Depth: o.Depth}
		o.Patterns, _, _ = o.Patterns.Insert(nil, g)
		o = changePatternHeads(o, g, false)
	}
	return o
}

// A single pattern contains exactly the origin's pending references. Reuse
// its immutable order trees rather than retaining two equivalent indexes.
// A later second pattern keeps its own roots, so holds remain scope-local.
func shareSinglePatternIndexes(o spineOrigin) spineOrigin {
	if o.Patterns == nil || o.Patterns.Len() != 1 {
		return o
	}
	key, value, ok := o.Patterns.Root().Minimum()
	if !ok {
		return o
	}
	g := value.(spinePatternGroup)
	if g.Breadth.Len() != o.Breadth.Len() || g.Depth.Len() != o.Depth.Len() {
		return o
	}
	g.Breadth, g.Depth = o.Breadth, o.Depth
	o.Patterns, _, _ = o.Patterns.Insert(key, g)
	return o
}

// Each pattern contributes at most one head per class. Holds never walk URLs.
func updatePatternGroup(o spineOrigin, ref *SpinePage, insert bool, holds *radix.Tree) spineOrigin {
	if o.Patterns == nil && ref.Pattern == "" {
		return o
	}
	o = initializePatternGroups(o)
	key := []byte(ref.Pattern)
	raw, found := o.Patterns.Get(key)
	g := spinePatternGroup{Breadth: newSpineOrderTree(), Depth: newSpineOrderTree()}
	if found {
		g = raw.(spinePatternGroup)
		o = changePatternHeads(o, g, true)
	} else if holds != nil {
		_, g.Held = holds.Get(patternHoldKey(ref.Origin, ref.Pattern))
	}
	if insert {
		g.Breadth = g.Breadth.insert(spineOrder(*ref, false), ref)
		g.Depth = g.Depth.insert(spineOrder(*ref, true), ref)
	} else {
		g.Breadth = g.Breadth.remove(spineOrder(*ref, false))
		g.Depth = g.Depth.remove(spineOrder(*ref, true))
	}
	if g.Breadth.Len() == 0 {
		o.Patterns, _, _ = o.Patterns.Delete(key)
	} else {
		o.Patterns, _, _ = o.Patterns.Insert(key, g)
		o = changePatternHeads(o, g, false)
	}
	return o
}
func setPatternHeld(view spineView, origin, pattern string, held bool) spineView {
	if view.PatternHolds == nil {
		view.PatternHolds = radix.New()
	}
	key := patternHoldKey(origin, pattern)
	if held {
		view.PatternHolds, _, _ = view.PatternHolds.Insert(key, true)
	} else {
		view.PatternHolds, _, _ = view.PatternHolds.Delete(key)
	}
	value, ok := view.Origins.Get([]byte(origin))
	if !ok {
		return view
	}
	o := value.(spineOrigin)
	before := o
	if o.Patterns == nil {
		return view
	}
	raw, ok := o.Patterns.Get([]byte(pattern))
	if !ok {
		return view
	}
	g := raw.(spinePatternGroup)
	o = changePatternHeads(o, g, true)
	g.Held = held
	o.Patterns, _, _ = o.Patterns.Insert([]byte(pattern), g)
	o = changePatternHeads(o, g, false)
	view = spineReadyDirectories(view, before, o)
	view.Origins, _, _ = view.Origins.Insert([]byte(origin), o)
	return view
}

type patternHold = trap.PatternHold

func loadPatternHolds(db *pebble.DB) (*radix.Tree, error) {
	return loadPatternHoldPrefix(db, "trap/pattern-hold/")
}
func loadPatternHoldPrefix(db *pebble.DB, namespace string) (*radix.Tree, error) {
	tree := radix.New()
	prefix := spineEvidenceKey([]byte(namespace))
	upper := append([]byte(nil), prefix...)
	upper[len(upper)-1]++
	iter, e := db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if e != nil {
		return nil, e
	}
	defer iter.Close()
	for iter.First(); iter.Valid(); iter.Next() {
		var h patternHold
		if e = json.Unmarshal(iter.Value(), &h); e != nil {
			return nil, e
		}
		if h.Origin == "" || h.Pattern == "" {
			return nil, errors.New("invalid trap pattern hold")
		}
		if h.Survey {
			tree, _, _ = tree.Insert(patternHoldKey(h.Origin, h.Pattern), h)
		} else {
			tree, _, _ = tree.Insert(patternHoldKey(h.Origin, h.Pattern), true)
		}
	}
	return tree, iter.Error()
}

type patternIndexState struct {
	After uint64 `json:"after"`
	Ready bool   `json:"ready"`
}

const patternIndexKey = "trap/pattern-index"

func (s *SpineStore) enablePatternGroups(ctx context.Context) error {
	if e := s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		if e := s.requirePreparedFormat(v, b, 31); e != nil {
			return e
		}
		raw, e := s.preparedURLValue(v, spineEvidenceKey([]byte(patternIndexKey)))
		if e != nil {
			return e
		}
		if len(raw) > 0 {
			return errSpineAlreadyCommitted
		}
		return preparedURLSet(v, b, spineEvidenceKey([]byte(patternIndexKey)), []byte(`{"after":0,"ready":false}`))
	}}).err; e != nil {
		return e
	}
	s.patternIndexEnabled.Store(true)
	return nil
}

// Upgrades at most 128 slots, with a durable cursor valid after page deletion.
func (s *SpineStore) buildPatternGroupsPass(ctx context.Context) (bool, error) {
	if !s.patternIndexEnabled.Load() {
		return true, nil
	}
	ready := false
	e := s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		var state patternIndexState
		raw, e := s.preparedURLValue(v, spineEvidenceKey([]byte(patternIndexKey)))
		if e != nil {
			return e
		}
		if e = json.Unmarshal(raw, &state); e != nil {
			return e
		}
		if state.Ready {
			ready = true
			return errSpineAlreadyCommitted
		}
		it := v.Pages.Root().Iterator()
		it.SeekLowerBound(spineKey('h', state.After+1))
		slots := 0
		exhausted := false
		for slots < 128 {
			_, value, ok := it.Next()
			if !ok {
				exhausted = true
				break
			}
			page := value.(SpinePage)
			if slots > 0 && slots+page.Count > 128 {
				break
			}
			if !page.PatternIndexed {
				payload, e := s.preparedURLValue(v, spineKey('p', page.Sequence))
				if e != nil {
					return e
				}
				work, e := decodePage(payload)
				if e != nil {
					return e
				}
				*v = spineRemove(*v, page)
				page.PatternIndexed = true
				page = rebuildSpinePage(page, work)
				*v = spineInsert(*v, page)
				data, e := json.Marshal(page)
				if e != nil {
					return e
				}
				if e = b.Set(spineKey('h', page.Sequence), data, nil); e != nil {
					return e
				}
				if e = s.restoreNativeOriginStates(v, page.Refs); e != nil {
					return e
				}
			}
			slots += page.Count
			state.After = page.Sequence
		}
		state.Ready = exhausted
		ready = exhausted
		raw, e = json.Marshal(state)
		if e != nil {
			return e
		}
		return preparedURLSet(v, b, spineEvidenceKey([]byte(patternIndexKey)), raw)
	}}).err
	return ready, e
}
func workPattern(w Work, indexed bool) string {
	if !indexed {
		return ""
	}
	shape, e := trap.Shape(w.URL)
	if e != nil {
		return ""
	}
	return shape.Pattern
}
func heldPatternAt(v *spineView, origin, pattern string) bool {
	if v.PatternHolds == nil {
		return false
	}
	_, ok := v.PatternHolds.Get(patternHoldKey(origin, pattern))
	return ok
}

// A configuration toggle changes derived active-origin directories, not durable
// URL state. Whole-site exclusions remain independently authoritative.
func (s *SpineStore) setPatternEnforcement(ctx context.Context, enabled bool) error {
	return s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		if v.PatternEnabled == enabled {
			return errSpineAlreadyCommitted
		}
		v.PatternEnabled = enabled
		v.ReadyOrigins = radix.New()
		v.ClassOrigins = [priorityClassCount]*radix.Tree{}
		it := v.Origins.Root().Iterator()
		for {
			_, raw, ok := it.Next()
			if !ok {
				break
			}
			if e := ctx.Err(); e != nil {
				return e
			}
			o := raw.(spineOrigin)
			o.PatternDisabled = !enabled
			o = rebuildPatternHeads(o)
			v.Origins, _, _ = v.Origins.Insert([]byte(o.Origin), o)
			*v = spineReadyDirectories(*v, spineOrigin{}, o)
		}
		return nil
	}}).err
}

func rebuildPatternHeads(o spineOrigin) spineOrigin {
	if o.Patterns == nil {
		return o
	}
	o.EligibleBreadth, o.EligibleDepth = newSpineOrderTree(), newSpineOrderTree()
	for i := range o.SurveyHeads {
		o.SurveyHeads[i] = newSpineOrderTree()
	}
	it := o.Patterns.Root().Iterator()
	for {
		_, raw, ok := it.Next()
		if !ok {
			break
		}
		o = changePatternHeads(o, raw.(spinePatternGroup), false)
	}
	return o
}

func setSurveyPatternHeld(v spineView, origin, pattern string, held bool) spineView {
	if v.SurveyHolds == nil {
		v.SurveyHolds = radix.New()
	}
	key := patternHoldKey(origin, pattern)
	if held {
		v.SurveyHolds, _, _ = v.SurveyHolds.Insert(key, patternHold{Survey: true, Epoch: v.SurveyEpoch, Origin: origin, Pattern: pattern})
	} else {
		v.SurveyHolds, _, _ = v.SurveyHolds.Delete(key)
	}
	raw, ok := v.Origins.Get([]byte(origin))
	if !ok {
		return v
	}
	o := raw.(spineOrigin)
	before := o
	if o.Patterns == nil {
		return v
	}
	raw, ok = o.Patterns.Get([]byte(pattern))
	if !ok {
		return v
	}
	g := raw.(spinePatternGroup)
	o = changePatternHeads(o, g, true)
	g.SurveyHeld = held
	o.Patterns, _, _ = o.Patterns.Insert([]byte(pattern), g)
	o = changePatternHeads(o, g, false)
	v = spineReadyDirectories(v, before, o)
	v.Origins, _, _ = v.Origins.Insert([]byte(origin), o)
	return v
}
func setPatternPriority(v spineView, origin, pattern string, priority int, families ...string) spineView {
	raw, ok := v.Origins.Get([]byte(origin))
	if !ok {
		return v
	}
	o := raw.(spineOrigin)
	before := o
	if o.Patterns == nil {
		return v
	}
	raw, ok = o.Patterns.Get([]byte(pattern))
	if !ok {
		return v
	}
	g := raw.(spinePatternGroup)
	o = changePatternHeads(o, g, true)
	g.Priority = priority
	if len(families) > 0 {
		g.Family = families[0]
	}
	g.PriorityLoaded = true
	o.Patterns, _, _ = o.Patterns.Insert([]byte(pattern), g)
	o = changePatternHeads(o, g, false)
	v = spineReadyDirectories(v, before, o)
	v.Origins, _, _ = v.Origins.Insert([]byte(origin), o)
	return v
}
func originPatternGroup(o spineOrigin, pattern string) spinePatternGroup {
	raw, ok := o.Patterns.Get([]byte(pattern))
	if !ok {
		return spinePatternGroup{}
	}
	return raw.(spinePatternGroup)
}

func (s *SpineStore) setSurveyMode(ctx context.Context, enabled bool, epoch string) error {
	return s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		if v.SurveyMode == enabled && v.SurveyEpoch == epoch {
			return errSpineAlreadyCommitted
		}
		v.SurveyMode = enabled
		v.SurveyEpoch = epoch
		v.ReadyOrigins = radix.New()
		v.ClassOrigins = [priorityClassCount]*radix.Tree{}
		it := v.Origins.Root().Iterator()
		for {
			key, raw, ok := it.Next()
			if !ok {
				break
			}
			o := raw.(spineOrigin)
			o.SurveyMode = enabled
			o.PatternDisabled = !v.PatternEnabled
			if o.Patterns != nil {
				o.EligibleBreadth = newSpineOrderTree()
				o.EligibleDepth = newSpineOrderTree()
				for i := range o.SurveyHeads {
					o.SurveyHeads[i] = newSpineOrderTree()
				}
				groups := o.Patterns.Root().Iterator()
				for {
					groupKey, g, ok := groups.Next()
					if !ok {
						break
					}
					group := g.(spinePatternGroup)
					group.SurveyHeld = activeSurveyHold(*v, o.Origin, string(groupKey))
					if enabled && !group.PriorityLoaded {
						data, e := s.preparedURLValue(v, patternFindingKey(o.Site, trap.FindingID(o.Origin, string(groupKey))))
						if e != nil {
							return e
						}
						if len(data) > 0 {
							var f trap.Finding
							if e = json.Unmarshal(data, &f); e != nil {
								return e
							}
							group.Priority = f.SurveyPriority()
							group.Family = f.Family
						}
						group.PriorityLoaded = true
					}
					o.Patterns, _, _ = o.Patterns.Insert(groupKey, group)
					o = changePatternHeads(o, group, false)
				}
			}
			v.Origins, _, _ = v.Origins.Insert(key, o)
			*v = spineReadyDirectories(*v, spineOrigin{}, o)
		}
		return nil
	}}).err
}

// Only active pattern groups get resident priorities. Retained observations
// remain on disk and do not participate in ordinary scheduling scans.
func (s *SpineStore) restorePatternPriorities(v *spineView, refs []SpinePage) error {
	if !v.SurveyMode {
		return nil
	}
	seen := map[string]bool{}
	for _, ref := range refs {
		key := ref.Origin + "\x00" + ref.Pattern
		if ref.Pattern == "" || seen[key] {
			continue
		}
		seen[key] = true
		raw, ok := v.Origins.Get([]byte(ref.Origin))
		if !ok {
			continue
		}
		o := raw.(spineOrigin)
		if o.Patterns == nil {
			continue
		}
		g := originPatternGroup(o, ref.Pattern)
		if g.PriorityLoaded {
			continue
		}
		data, e := s.preparedURLValue(v, patternFindingKey(ref.Site, trap.FindingID(ref.Origin, ref.Pattern)))
		if e != nil {
			return e
		}
		priority := 0
		if len(data) > 0 {
			var f trap.Finding
			if e = json.Unmarshal(data, &f); e != nil {
				return e
			}
			priority = f.SurveyPriority()
			g.Family = f.Family
		}
		*v = setPatternPriority(*v, ref.Origin, ref.Pattern, priority, g.Family)
	}
	return nil
}

func activeSurveyHold(v spineView, origin, pattern string) bool {
	if !v.SurveyMode || v.SurveyHolds == nil {
		return false
	}
	raw, ok := v.SurveyHolds.Get(patternHoldKey(origin, pattern))
	if !ok {
		return false
	}
	h, ok := raw.(patternHold)
	return ok && h.Epoch == v.SurveyEpoch
}
