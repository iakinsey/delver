package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"time"
)

type patternReconcileState struct {
	Epoch    string `json:"epoch"`
	After    []byte `json:"after,omitempty"`
	Complete bool   `json:"complete"`
}

// Reconcile once per policy generation, after pending routing is indexed.
// A finding confirmed during migration must not require another network fetch
// before its hold takes effect. Existing owners process eight records per turn.
func (s *SpineStore) reconcilePatternHoldsPass(ctx context.Context, settings trap.Settings) (bool, error) {
	worked := false
	fence := s.policy.WriteFence()
	var refs []string
	e := s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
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
		if !index.Ready {
			return errSpineAlreadyCommitted
		}
		generation, _ := json.Marshal(struct {
			Expanded  trap.ExpandedSettings
			Automatic bool
			Enabled   bool
		}{settings.Expanded, settings.Automatic, settings.Enabled})
		epoch := trap.Digest(string(generation))
		key := spineEvidenceKey([]byte("trap/pattern-reconcile"))
		raw, e = s.preparedURLValue(v, key)
		if e != nil {
			return e
		}
		state := patternReconcileState{}
		if len(raw) > 0 {
			if e = json.Unmarshal(raw, &state); e != nil {
				return e
			}
		}
		previousState := state
		if state.Epoch != epoch {
			state = patternReconcileState{Epoch: epoch}
		}
		if state.Complete {
			return errSpineAlreadyCommitted
		}
		rows, e := (spineEvidenceReader{store: s, view: v}).Scan(ctx, []byte("trap/pattern/"), state.After, 8)
		if e != nil {
			return e
		}
		processed, totalBytes := 0, 0
		for _, row := range rows {
			if processed > 0 && totalBytes+len(row.Value) > 2<<20 {
				break
			}
			processed++
			totalBytes += len(row.Value)
			locations, e := codec.CompactMutationWriteReferences([]codec.Mutation{{Record: row}})
			if e != nil {
				return e
			}
			blocked := false
			for _, location := range locations {
				if e = s.policy.Check(location); errors.Is(e, protection.ErrBlocked) {
					blocked = true
					break
				} else if e != nil {
					return e
				}
			}
			if blocked {
				continue
			}
			if e != nil {
				return e
			}
			state.After = bytes.Clone(row.Key)
			var f trap.Finding
			if e = json.Unmarshal(row.Value, &f); e != nil {
				return e
			}
			prior := bytes.Clone(row.Value)
			previousStatus := f.Status
			f, e = trap.ReevaluatePattern(f, settings.Expanded, time.Now().Unix())
			if e != nil {
				return e
			}
			held := v.PatternEnabled && settings.Automatic && settings.Enabled && settings.Expanded.Enabled && !f.Exempt && (f.Status == "confirmed" || f.Status == "suppressed")
			if held {
				f.Status = "suppressed"
			} else if f.Status == "suppressed" {
				f.Status = "confirmed"
			}
			if f.Status != previousStatus {
				f.Transitions = append(f.Transitions, trap.Transition{At: time.Now().Unix(), Status: f.Status, Reason: "routing_reconciled"})
				if len(f.Transitions) > 16 {
					f.Transitions = f.Transitions[len(f.Transitions)-16:]
				}
			}
			value, e := json.Marshal(f)
			if e != nil {
				return e
			}
			var hold []byte
			if held {
				hold, _ = json.Marshal(patternHold{Site: f.Site, Origin: f.Origin, Pattern: f.Pattern})
			}
			updates := []codec.Mutation{{Record: codec.Record{Key: row.Key, Value: value}}, {Record: codec.Record{Key: []byte("trap/pattern-hold/" + f.Site + "/" + f.ID), Value: hold}, Delete: !held}}
			locations, e = codec.CompactMutationWriteReferences(updates)
			if e != nil {
				return e
			}
			refs = append(refs, locations...)
			if !bytes.Equal(prior, value) {
				if e = preparedURLSet(v, b, spineEvidenceKey(row.Key), value); e != nil {
					return e
				}
			}
			if e = preparedURLSet(v, b, patternHeldKey(f.Site, f.ID), hold); e != nil {
				return e
			}
			*v = setPatternHeld(*v, f.Origin, f.Pattern, held)
			*v = setPatternPriority(*v, f.Origin, f.Pattern, f.SurveyPriority(), f.Family)
			if f.Reported {
				f.Observations = nil
				if e = s.appendTrapReport(v, b, report.TrapUpdate{Site: f.Site, Finding: &f}); e != nil {
					return e
				}
			}
		}
		state.Complete = len(rows) < 8 && processed == len(rows)
		if state.Complete {
			state.After = nil
		}
		if previousState.Epoch == state.Epoch && previousState.Complete == state.Complete && bytes.Equal(previousState.After, state.After) {
			return errSpineAlreadyCommitted
		}
		worked = true
		raw, e = json.Marshal(state)
		if e != nil {
			return e
		}
		return preparedURLSet(v, b, key, raw)
	}}).err
	return worked, e
}
