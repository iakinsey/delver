package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

func patternFindingKey(canonical, id string) []byte {
	return spineEvidenceKey([]byte("trap/pattern/" + canonical + "/" + id))
}
func patternHeldKey(canonical, id string) []byte {
	return spineEvidenceKey([]byte("trap/pattern-hold/" + canonical + "/" + id))
}
func (s *SpineStore) observePattern(ctx context.Context, id string, at int64, p trap.PageEvidence, settings trap.Settings) (trap.Finding, error) {
	var out trap.Finding
	canonical := site.Key(p.URI)
	u, e := url.Parse(p.URI)
	if e != nil || canonical == "" || !s.buckets[readyBucket(canonical, 4096)] {
		return out, ErrFenced
	}
	origin := u.Scheme + "://" + u.Host
	findingID := trap.FindingID(origin, p.Shape.Pattern)
	key := patternFindingKey(canonical, findingID)
	if e := s.policy.Check(p.URI); e != nil {
		return out, e
	}
	if p.Source != "" {
		if e := s.policy.Check(p.Source); errors.Is(e, protection.ErrBlocked) {
			p.Source = ""
			p.SourceSite = ""
			p.SourceHash = ""
		} else if e != nil {
			return out, e
		}
	}
	fence := s.policy.WriteFence()
	e = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany([]string{p.URI, p.Source}, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		settingsRaw, _ := json.Marshal(settings.Expanded)
		receiptKey := spineEvidenceKey([]byte("native/trap-owner-receipt/pattern/" + canonical + "/" + trap.Digest(string(settingsRaw)) + "/" + trap.Digest(id)))
		receipt, e := s.preparedURLValue(v, receiptKey)
		if e != nil {
			return e
		}
		raw, e := s.preparedURLValue(v, key)
		if e != nil {
			return e
		}
		if len(receipt) > 0 {
			if len(raw) > 0 {
				if e = json.Unmarshal(raw, &out); e != nil {
					return e
				}
				out.Observations = nil
			}
			return errSpineAlreadyCommitted
		}
		prior := append([]byte(nil), raw...)
		var previous trap.Finding
		if len(raw) > 0 {
			if e = json.Unmarshal(raw, &previous); e != nil {
				return e
			}
		}
		f, e := trap.ObservePattern(previous, id, canonical, at, p, settings.Expanded)
		if e != nil {
			return e
		}
		var index patternIndexState
		raw, e = s.preparedURLValue(v, spineEvidenceKey([]byte(patternIndexKey)))
		if e != nil {
			return e
		}
		if len(raw) > 0 {
			if e = json.Unmarshal(raw, &index); e != nil {
				return e
			}
		}
		hold := settings.Enabled && settings.Automatic && settings.Expanded.Enabled && index.Ready && (f.Status == "confirmed" || f.Status == "suppressed") && !f.Exempt
		if hold && f.Status != "suppressed" {
			f.Status = "suppressed"
			f.Transitions = append(f.Transitions, trap.Transition{At: at, Status: f.Status, Reason: f.Reason})
			if len(f.Transitions) > 16 {
				f.Transitions = f.Transitions[len(f.Transitions)-16:]
			}
		}
		f.Reported = previous.Reported || len(f.Signals) > 0
		data, e := json.Marshal(f)
		if e != nil {
			return e
		}
		if len(data) > 1<<20 {
			return errors.New("trap observation window exceeds byte limit")
		}
		if bytes.Equal(prior, data) {
			out = f
			out.Observations = nil
			return errSpineAlreadyCommitted
		}
		receipt, _ = json.Marshal(struct {
			URI string `json:"uri"`
			At  int64  `json:"at"`
		}{p.URI, at})
		if e = preparedURLSet(v, b, receiptKey, receipt); e != nil {
			return e
		}
		if e = preparedURLSet(v, b, key, data); e != nil {
			return e
		}
		if hold {
			value, _ := json.Marshal(patternHold{Site: canonical, Origin: origin, Pattern: f.Pattern})
			if e = preparedURLSet(v, b, patternHeldKey(canonical, findingID), value); e != nil {
				return e
			}
		} else {
			if e = preparedURLSet(v, b, patternHeldKey(canonical, findingID), nil); e != nil {
				return e
			}
		}
		*v = setPatternHeld(*v, origin, f.Pattern, hold)
		*v = setPatternPriority(*v, origin, f.Pattern, f.SurveyPriority(), f.Family)
		f.Observations = nil
		if f.Reported {
			if e = s.appendTrapReport(v, b, report.TrapUpdate{Site: canonical, Finding: &f}); e != nil {
				return e
			}
		}
		out = f
		return s.requirePreparedFormat(v, b, 31)
	}}).err
	return out, e
}
func (q *PagedQueue) observePatternAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, settings trap.Settings) error {
	if !settings.Enabled || !settings.Expanded.Enabled {
		return nil
	}
	uri := c.EffectiveURI
	if uri == "" {
		uri = c.URI
	}
	if !c.Success || c.HTTPCode < 200 || c.HTTPCode >= 300 {
		return nil
	}
	p, e := content.TrapEvidence(c)
	if e != nil {
		return e
	}
	if e := p.Validate(); e != nil {
		return e
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return e
	}
	at := c.Timestamp
	if at == 0 {
		at = time.Now().Unix()
	}
	finding, observeErr := sources[q.ownerIndex(site.Key(uri))].Store.observePattern(ctx, id, at, p, settings)
	e = observeErr
	if e == nil && q.options.Strategy == TrapSurvey {
		q.owners[q.ownerIndex(site.Key(uri))].call(ctx, readyCommand{kind: "survey_priority", work: Work{Origin: finding.Origin, URL: uri, SurveyPriority: finding.SurveyPriority(), SurveyFamily: finding.Family}})
	}
	if e == nil {
		q.signalAnalysisReport(ctx)
	}
	return e
}
func (q *PagedQueue) TrapURLBlocked(ctx context.Context, uri string) (bool, error) {
	blocked, e := q.TrapSiteBlocked(ctx, uri)
	if e != nil || blocked {
		return blocked, e
	}
	if q.options.Traps == nil || !q.options.Traps.Expanded.Enabled {
		return false, nil
	}
	shape, e := trap.Shape(uri)
	if e != nil {
		return false, e
	}
	u, _ := url.Parse(uri)
	sources, e := q.NativeReportSources()
	if e != nil {
		return false, e
	}
	v := sources[q.ownerIndex(site.Key(uri))].Store.view.Load()
	held := v.PatternEnabled && heldPatternAt(v, u.Scheme+"://"+u.Host, shape.Pattern)
	if !held && v.SurveyMode && v.SurveyHolds != nil {
		held = activeSurveyHold(*v, u.Scheme+"://"+u.Host, shape.Pattern)
	}
	return held, ctx.Err()
}
func (s *SpineStore) SetTrapPatternExempt(ctx context.Context, canonical, id string, exempt bool, settings ...trap.ExpandedSettings) error {
	if len(id) != 64 || !s.buckets[readyBucket(canonical, 4096)] {
		return ErrFenced
	}
	key := patternFindingKey(canonical, id)
	var refs []string
	fence := s.policy.WriteFence()
	return s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		raw, e := s.preparedURLValue(v, key)
		if e != nil {
			return e
		}
		if len(raw) == 0 {
			return fmt.Errorf("trap finding not found")
		}
		var f trap.Finding
		if e = json.Unmarshal(raw, &f); e != nil {
			return e
		}
		refs = append([]string{f.Origin}, f.Examples...)
		if e := s.policy.Check(f.Origin); e != nil {
			return e
		} // exemptions cannot override protection
		f.Exempt = exempt
		at := time.Now().Unix()
		f.Status = "suspected"
		f.Reason = "operator_reenabled"
		if exempt {
			f.Status = "exempt"
			f.Reason = "operator_exemption"
		} else {
			p := f.Settings
			if len(settings) > 0 {
				p = settings[0]
			}
			f, e = trap.ReevaluatePattern(f, p, at)
			if e != nil {
				return e
			}
		}
		held := !exempt && v.PatternEnabled && (f.Status == "confirmed" || f.Status == "suppressed")
		if held {
			raw, e := s.preparedURLValue(v, spineEvidenceKey([]byte(patternIndexKey)))
			if e != nil {
				return e
			}
			var index patternIndexState
			if len(raw) > 0 {
				if e = json.Unmarshal(raw, &index); e != nil {
					return e
				}
			}
			held = index.Ready
		}
		if held {
			f.Status = "suppressed"
		}
		f.Transitions = append(f.Transitions, trap.Transition{At: at, Status: f.Status, Reason: f.Reason})
		if len(f.Transitions) > 16 {
			f.Transitions = f.Transitions[len(f.Transitions)-16:]
		}
		f.Reported = true
		data, e := json.Marshal(f)
		if e != nil {
			return e
		}
		if e = preparedURLSet(v, b, key, data); e != nil {
			return e
		}
		var hold []byte
		if held {
			hold, _ = json.Marshal(patternHold{Site: canonical, Origin: f.Origin, Pattern: f.Pattern})
		}
		if e = preparedURLSet(v, b, patternHeldKey(canonical, id), hold); e != nil {
			return e
		}
		*v = setPatternHeld(*v, f.Origin, f.Pattern, held)
		*v = setPatternPriority(*v, f.Origin, f.Pattern, f.SurveyPriority(), f.Family)
		if e = preparedURLSet(v, b, spineEvidenceKey([]byte("trap/survey-hold/"+canonical+"/"+id)), nil); e != nil {
			return e
		}
		*v = setSurveyPatternHeld(*v, f.Origin, f.Pattern, false)
		f.Observations = nil
		return s.appendTrapReport(v, b, report.TrapUpdate{Site: canonical, Finding: &f})
	}}).err
}
func (q *PagedQueue) SetTrapPatternExempt(ctx context.Context, canonical, id string, exempt bool) error {
	sources, e := q.NativeReportSources()
	if e != nil {
		return e
	}
	store := sources[q.ownerIndex(canonical)].Store
	if q.options.Traps != nil {
		e = store.SetTrapPatternExempt(ctx, canonical, id, exempt, q.options.Traps.Expanded)
	} else {
		e = store.SetTrapPatternExempt(ctx, canonical, id, exempt)
	}
	if e == nil {
		v, readErr := store.acquireSpineView(true)
		if readErr != nil {
			return readErr
		}
		raw, readErr := store.preparedURLValue(v, patternFindingKey(canonical, id))
		v.reader.release()
		if readErr != nil {
			return readErr
		}
		var f trap.Finding
		if readErr = json.Unmarshal(raw, &f); readErr != nil {
			return readErr
		}
		answer := q.owners[q.ownerIndex(canonical)].call(ctx, readyCommand{kind: "cool_pattern", pattern: f.Pattern, work: Work{Origin: f.Origin}})
		if answer.err != nil {
			return answer.err
		}
		q.signal()
		q.signalReports()
	}
	return e
}
