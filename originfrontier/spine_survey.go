package originfrontier

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

type surveyScope = trap.SurveyScope
type surveyDelivery = trap.SurveyDelivery

var errSurveyBudget = errors.New("survey budget exhausted")

func surveySettingsEpoch(s *trap.Settings) string {
	if s == nil {
		return ""
	}
	raw, _ := json.Marshal(s.Survey.Effective())
	return trap.Digest(string(raw))
}
func surveyKey(epoch, kind, key string) []byte {
	return spineEvidenceKey([]byte("trap/survey/" + epoch + "/" + kind + "/" + key))
}
func surveyDeliveryKey(canonical, id string) []byte {
	return spineEvidenceKey([]byte("trap/survey-delivery/" + canonical + "/" + trap.Digest(id)))
}
func readSurveyScope(s *SpineStore, v *spineView, key []byte) (surveyScope, error) {
	raw, e := s.preparedURLValue(v, key)
	if e != nil {
		return surveyScope{}, e
	}
	var state surveyScope
	if len(raw) > 0 {
		e = json.Unmarshal(raw, &state)
	}
	if e != nil {
		return surveyScope{}, e
	}
	// A family aggregate is derived from all retained members. Cleanup deletes
	// an aggregate containing a quarantined member; do not rewrite that stale
	// aggregate while cleanup is pending, or block an unrelated delivery on it.
	for _, member := range state.Members {
		if e := s.policy.Check(site.HTTPURL(member)); errors.Is(e, protection.ErrBlocked) {
			return surveyScope{}, nil
		} else if e != nil {
			return surveyScope{}, e
		}
	}
	return state, e
}
func putSurveyScope(s *SpineStore, v *spineView, b *pebble.Batch, key []byte, state surveyScope) error {
	raw, e := json.Marshal(state)
	if e != nil {
		return e
	}
	if len(raw) > 512<<10 {
		return errors.New("survey accounting exceeds byte budget")
	}
	return preparedURLSet(v, b, key, raw)
}
func (s *SpineStore) reserveFamilySurvey(ctx context.Context, family, canonical, id string, p trap.SurveySettings) (bool, error) {
	decoded, err := hex.DecodeString(family)
	if err != nil || len(decoded) != 12 || !s.buckets[TrapFamilyBucket(family)] {
		return false, ErrFenced
	}
	allowed := false
	fence := s.policy.WriteFence()
	e := s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany([]string{site.HTTPURL(canonical)}, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		key := surveyKey(v.SurveyEpoch, "family", family)
		state, e := readSurveyScope(s, v, key)
		if e != nil {
			return e
		}
		known := false
		for _, member := range state.Members {
			if member == canonical {
				known = true
			}
		}
		if !known && len(state.Members) >= p.FamilySites {
			return errSpineAlreadyCommitted
		}
		next, ok, e := state.Budget.Reserve(id, p.FamilyBudget)
		if e != nil {
			return e
		}
		allowed = ok
		if ok && next.Used > state.Budget.Used {
			counts := make(map[string]int, len(state.MemberCounts)+1)
			for member, count := range state.MemberCounts {
				counts[member] = count
			}
			counts[canonical]++
			state.MemberCounts = counts
		}
		state.Budget = next
		if ok && !known {
			state.Members = append(append([]string(nil), state.Members...), canonical)
		}
		return putSurveyScope(s, v, b, key, state)
	}}).err
	return allowed, e
}
func (s *SpineStore) cancelFamilySurvey(ctx context.Context, family, id, canonical string) error {
	fence := s.policy.WriteFence()
	var refs []string
	return s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		key := surveyKey(v.SurveyEpoch, "family", family)
		state, e := readSurveyScope(s, v, key)
		if e != nil {
			return e
		}
		if !state.Budget.Outstanding[id] {
			return errSpineAlreadyCommitted
		}
		for _, member := range state.Members {
			refs = append(refs, site.HTTPURL(member))
		}
		state.Budget = state.Budget.CancelReservation(id)
		if count := state.MemberCounts[canonical]; count > 0 {
			counts := make(map[string]int, len(state.MemberCounts))
			for member, count := range state.MemberCounts {
				counts[member] = count
			}
			counts[canonical]--
			if counts[canonical] == 0 {
				delete(counts, canonical)
				members := []string{}
				for _, member := range state.Members {
					if member != canonical {
						members = append(members, member)
					}
				}
				state.Members = members
			}
			state.MemberCounts = counts
		}
		return putSurveyScope(s, v, b, key, state)
	}}).err
}
func (s *SpineStore) reserveSiteSurvey(ctx context.Context, w Work, f trap.Finding, p trap.SurveySettings, family ...surveyScope) (bool, error) {
	if w.RequestID == "" {
		return false, errors.New("survey delivery identity unavailable")
	}
	id := trap.Digest(w.RequestID)
	allowed := false
	fence := s.policy.WriteFence()
	e := s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany([]string{w.URL}, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		receipt := surveyDeliveryKey(w.Site, w.RequestID)
		raw, e := s.preparedURLValue(v, receipt)
		if e != nil {
			return e
		}
		if len(raw) > 0 {
			allowed = true
			return errSpineAlreadyCommitted
		}
		scopes := []struct {
			kind, key string
			limit     int
		}{{"pattern", w.Site + "/" + f.ID, p.PatternBudget}, {"site", w.Site, p.SiteBudget}}
		for _, scope := range scopes {
			key := surveyKey(v.SurveyEpoch, scope.kind, scope.key)
			state, e := readSurveyScope(s, v, key)
			if e != nil {
				return e
			}
			next, ok, e := state.Budget.Reserve(id, scope.limit)
			if e != nil {
				return e
			}
			if !ok {
				return errSurveyBudget
			}
			state.Budget = next
			if e = putSurveyScope(s, v, b, key, state); e != nil {
				return e
			}
		}
		raw, e = json.Marshal(surveyDelivery{Settings: p, Epoch: v.SurveyEpoch, ID: id, URI: w.URL, Family: f.Family, Pattern: f.Pattern})
		if e != nil {
			return e
		}
		if e = preparedURLSet(v, b, receipt, raw); e != nil {
			return e
		}
		v.SurveyReceipts = true
		if e = s.projectSurveySummary(v, b, w.Site, f.ID, p, "", "", family...); e != nil {
			return e
		}
		allowed = true
		return s.requirePreparedFormat(v, b, 31)
	}}).err
	if errors.Is(e, errSurveyBudget) {
		return false, nil
	}
	return allowed, e
}

// Reservation occurs before publication/host/execution permits. Each partial
// shard commit has the same stable delivery identity and is safe to replay.
func (q *PagedQueue) surveyAdmission(ctx context.Context, w Work) (bool, error) {
	if q.options.Strategy != TrapSurvey || w.SurveyPriority <= 0 {
		return true, nil
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return false, e
	}
	store := sources[q.ownerIndex(w.Site)].Store
	shape, e := trap.Shape(w.URL)
	if e != nil {
		return false, e
	}
	findingID := trap.FindingID(w.Origin, shape.Pattern)
	v, e := store.acquireSpineView(true)
	if e != nil {
		return false, e
	}
	receipt, e := store.preparedURLValue(v, surveyDeliveryKey(w.Site, w.RequestID))
	if e != nil {
		v.reader.release()
		return false, e
	}
	if len(receipt) > 0 {
		v.reader.release()
		return true, nil
	}
	raw, e := store.preparedURLValue(v, patternFindingKey(w.Site, findingID))
	v.reader.release()
	if e != nil {
		return false, e
	}
	if len(raw) == 0 {
		return true, nil
	}
	var f trap.Finding
	if e = json.Unmarshal(raw, &f); e != nil {
		return false, e
	}
	if f.Exempt {
		return true, nil
	}
	p := q.options.Traps.Survey.Effective()
	id := trap.Digest(w.RequestID)
	var familyStore *SpineStore
	var familySummary []surveyScope
	if f.Family != "" {
		familyStore = sources[int(q.options.Layout.Owners[TrapFamilyBucket(f.Family)])].Store
		allowed, e := familyStore.reserveFamilySurvey(ctx, f.Family, w.Site, id, p)
		if e != nil {
			return false, e
		}
		if !allowed {
			return false, store.stopSurveyPattern(ctx, w.Site, f, p, "family_budget")
		}
		view, e := familyStore.acquireSpineView(true)
		if e != nil {
			return false, e
		}
		state, e := readSurveyScope(familyStore, view, surveyKey(view.SurveyEpoch, "family", f.Family))
		view.reader.release()
		if e != nil {
			return false, e
		}
		familySummary = []surveyScope{state}
	}
	allowed, e := store.reserveSiteSurvey(ctx, w, f, p, familySummary...)
	if e != nil || !allowed {
		if familyStore != nil {
			e = errors.Join(e, familyStore.cancelFamilySurvey(ctx, f.Family, id, w.Site))
		}
		if e == nil {
			e = store.stopSurveyPattern(ctx, w.Site, f, p, "pattern_or_site_budget")
		}
		return false, e
	}
	return true, nil
}
func (s *SpineStore) stopSurveyPattern(ctx context.Context, canonical string, f trap.Finding, p trap.SurveySettings, reason string) error {
	fence := s.policy.WriteFence()
	return s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany([]string{f.Origin}, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		if e := s.projectSurveySummary(v, b, canonical, f.ID, p, "budget_exhausted", reason); e != nil {
			return e
		}
		raw, e := json.Marshal(patternHold{Site: canonical, Origin: f.Origin, Pattern: f.Pattern, Survey: true, Epoch: v.SurveyEpoch})
		if e != nil {
			return e
		}
		key := spineEvidenceKey([]byte("trap/survey-hold/" + canonical + "/" + f.ID))
		if e = preparedURLSet(v, b, key, raw); e != nil {
			return e
		}
		*v = setSurveyPatternHeld(*v, f.Origin, f.Pattern, true)
		return nil
	}}).err
}
func (s *SpineStore) finishSurveyScope(ctx context.Context, epoch, kind, key, id, characterization string, noNew int) error {
	fence := s.policy.WriteFence()
	var refs []string
	return s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		k := surveyKey(epoch, kind, key)
		state, e := readSurveyScope(s, v, k)
		if e != nil {
			return e
		}
		if !state.Budget.Outstanding[id] {
			return errSpineAlreadyCommitted
		}
		for _, member := range state.Members {
			refs = append(refs, site.HTTPURL(member))
		}
		state.Budget, e = state.Budget.Complete(id, characterization, noNew)
		if e != nil {
			return e
		}
		return putSurveyScope(s, v, b, k, state)
	}}).err
}
func (q *PagedQueue) finishSurveyAnalysis(ctx context.Context, c message.CompositeAnalysis) error {
	// A strategy edit does not abandon reservations made by the prior run.
	if c.RequestID == "" {
		return nil
	}
	canonical := site.Key(c.URI)
	sources, e := q.NativeReportSources()
	if e != nil {
		return e
	}
	store := sources[q.ownerIndex(canonical)].Store
	if !store.view.Load().SurveyReceipts {
		return nil
	}
	key := surveyDeliveryKey(canonical, string(c.RequestID))
	v, e := store.acquireSpineView(true)
	if e != nil {
		return e
	}
	raw, e := store.preparedURLValue(v, key)
	v.reader.release()
	if e != nil || len(raw) == 0 {
		return e
	}
	var delivery surveyDelivery
	if e = json.Unmarshal(raw, &delivery); e != nil {
		return e
	}
	if delivery.Completed {
		return nil
	}
	if e = store.policy.Check(delivery.URI); e != nil {
		return e
	}
	u, e := url.Parse(delivery.URI)
	if e != nil {
		return e
	}
	findingID := trap.FindingID(u.Scheme+"://"+u.Host, delivery.Pattern)
	v, e = store.acquireSpineView(true)
	if e != nil {
		return e
	}
	raw, e = store.preparedURLValue(v, patternFindingKey(canonical, findingID))
	v.reader.release()
	if e != nil {
		return e
	}
	characterization := "transport_failure"
	if len(raw) > 0 {
		var f trap.Finding
		if e = json.Unmarshal(raw, &f); e != nil {
			return e
		}
		characterization = surveyCharacterization(f)
	}
	// Complete under the settings that admitted this logical delivery, even
	// after a restart with different budgets. Old receipts use the defaults.
	p := delivery.Settings.Effective()
	if delivery.Family != "" {
		owner := sources[int(q.options.Layout.Owners[TrapFamilyBucket(delivery.Family)])].Store
		if e = owner.finishSurveyScope(ctx, delivery.Epoch, "family", delivery.Family, delivery.ID, characterization, p.NoNewEvidence); e != nil {
			return e
		}
	}
	fence := store.policy.WriteFence()
	return store.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return store.policy.GuardMany([]string{delivery.URI}, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		scopes := []struct{ kind, key string }{{"pattern", canonical + "/" + findingID}, {"site", canonical}}
		for _, scope := range scopes {
			k := surveyKey(delivery.Epoch, scope.kind, scope.key)
			state, e := readSurveyScope(store, v, k)
			if e != nil {
				return e
			}
			state.Budget, e = state.Budget.Complete(delivery.ID, characterization, p.NoNewEvidence)
			if e != nil {
				return e
			}
			if e = putSurveyScope(store, v, b, k, state); e != nil {
				return e
			}
		}
		delivery.Completed = true
		if delivery.Epoch == v.SurveyEpoch {
			if e := store.projectSurveySummary(v, b, canonical, findingID, p, "", ""); e != nil {
				return e
			}
		}
		raw, e := json.Marshal(delivery)
		if e != nil {
			return e
		}
		return preparedURLSet(v, b, key, raw)
	}}).err
}

// More samples and slightly different ratios are not new characterization.
// Count a changed decision or newly matched mechanism, independent of order.
func surveyCharacterization(f trap.Finding) string {
	mechanisms := []string{}
	for _, signal := range f.Signals {
		if signal.Met {
			mechanisms = append(mechanisms, signal.Group+"/"+signal.Mechanism)
		}
	}
	sort.Strings(mechanisms)
	raw, _ := json.Marshal(struct {
		Status     string
		Mechanisms []string
	}{f.Status, mechanisms})
	return trap.Digest(string(raw))
}

func (s *SpineStore) projectSurveySummary(v *spineView, b *pebble.Batch, canonical, id string, p trap.SurveySettings, status, reason string, family ...surveyScope) error {
	key := patternFindingKey(canonical, id)
	raw, e := s.preparedURLValue(v, key)
	if e != nil {
		return e
	}
	if len(raw) == 0 {
		return nil
	}
	var f trap.Finding
	if e = json.Unmarshal(raw, &f); e != nil {
		return e
	}
	pattern, e := readSurveyScope(s, v, surveyKey(v.SurveyEpoch, "pattern", canonical+"/"+id))
	if e != nil {
		return e
	}
	siteScope, e := readSurveyScope(s, v, surveyKey(v.SurveyEpoch, "site", canonical))
	if e != nil {
		return e
	}
	if status == "" {
		status = pattern.Budget.Status
	}
	previous := f.Survey
	f.Survey = &trap.SurveySummary{Epoch: v.SurveyEpoch, Status: status, Reason: reason, PatternUsed: pattern.Budget.Used, PatternLimit: p.PatternBudget, SiteUsed: siteScope.Budget.Used, SiteLimit: p.SiteBudget, FamilyLimit: p.FamilyBudget, FamilySitesLimit: p.FamilySites, Outstanding: len(pattern.Budget.Outstanding), NoNew: pattern.Budget.NoNew}
	if len(family) > 0 {
		used, members := family[0].Budget.Used, len(family[0].Members)
		f.Survey.FamilyUsed, f.Survey.FamilySites = &used, &members
	} else if previous != nil && previous.Epoch == v.SurveyEpoch {
		f.Survey.FamilyUsed, f.Survey.FamilySites = previous.FamilyUsed, previous.FamilySites
	}
	f.Reported = true
	raw, e = json.Marshal(f)
	if e != nil {
		return e
	}
	if e = preparedURLSet(v, b, key, raw); e != nil {
		return e
	}
	f.Observations = nil
	return s.appendTrapReport(v, b, report.TrapUpdate{Site: canonical, Finding: &f})
}
