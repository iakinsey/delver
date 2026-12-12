package frontier

import (
	"context"
	"errors"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

var errAnalysisConflictBudget = errors.New("native analysis conflict budget exhausted")

// AccumulateAnalysis combines the existing native outcome and trap mutations.
// Preparation stays outside the publisher's writer lock. Badger validates its
// read set at the synchronous commit; conflicts restart the same delivery.
// No discovery or downstream acknowledgment precedes this commit.
func (s *Store) AccumulateAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	if !s.originCatalogSelected.Load() {
		return s.accumulateSequential(ctx, id, c, links)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	uri, err := Normalize(c.URI, "")
	if err != nil {
		return false, err
	}
	var observation *trap.Observation
	var adversarial features.Adversarial
	if c.LoadPermissive(features.AdversarialField, &adversarial) && adversarial.Structure != nil {
		o := *adversarial.Structure
		observation = &o
	}
	settings := s.repeatedSettings()
	var profile repetition.Profile
	var reason string
	if settings.Mode != "off" {
		profile, reason = repetition.Build(c, links, settings)
		if profile.Event == "" {
			profile.Event = id
		}
	}
	refs := []string{c.URI, c.EffectiveURI}
	trapEnabled := observation != nil && s.params.Traps != nil && s.params.Traps.Enabled && len(observation.Signature) == 64 && observation.Tokens >= 5
	if trapEnabled {
		refs = append(refs, observation.URI, site.HTTPURL(observation.Site))
	}
	blocked := false
	err = s.policy.GuardMany(refs, func() error {
		gateway, err := s.prepareGatewayMutation(ctx, c, links)
		if err != nil {
			return err
		}
		if trapEnabled {
			kept := make([]string, 0, len(observation.Destinations))
			for _, destination := range observation.Destinations {
				if err := s.policy.Check(site.HTTPURL(destination)); errors.Is(err, protection.ErrBlocked) {
					continue
				} else if err != nil {
					return err
				}
				kept = append(kept, destination)
			}
			observation.Destinations = kept
		}
		// Preserve observation order with the existing standalone trap API.
		serialWait := time.Now()
		s.trapMu.Lock()
		s.publisherDuration("analysis_serial_wait", time.Since(serialWait))
		locked := true
		defer func() {
			if locked {
				s.trapMu.Unlock()
			}
		}()
		for conflicts := 0; ; {
			if err := ctx.Err(); err != nil {
				return err
			}
			started := time.Now()
			tx := s.db.NewTransaction(true)
			s.publisherDuration("analysis_snapshot_wait", time.Since(started))
			prepare := time.Now()
			var repeated func(*badger.Txn) error
			if settings.Mode != "off" {
				repeated = func(tx *badger.Txn) error {
					if err := s.observeRepeated(tx, profile, reason, true, 0); err != nil {
						return err
					}
					return s.recordRepeatedForward(tx, profile, true, 0)
				}
			}
			err := s.outcomeTx(tx, uri, c.FetcherResponse, repeated)
			s.publisherDuration("analysis_prepare_outcome", time.Since(prepare))
			blocked = false
			if err == nil && gateway != nil {
				prepare = time.Now()
				blocked, err = gateway(tx)
				s.publisherDuration("analysis_prepare_gateway", time.Since(prepare))
			}
			if err == nil && trapEnabled {
				prepare = time.Now()
				trapBlocked, changed := false, false
				err = s.prepareTrapMutation(tx, *observation, &trapBlocked, &changed)
				s.publisherDuration("analysis_prepare_trap", time.Since(prepare))
			}
			if err == nil {
				wait := time.Now()
				s.mu.Lock()
				s.publisherDuration("analysis_commit_wait", time.Since(wait))
				err = ctx.Err()
				if err == nil {
					commit := time.Now()
					err = tx.Commit()
					s.publisherDuration("analysis_commit", time.Since(commit))
				}
				s.mu.Unlock()
			}
			tx.Discard()
			s.measure(started, err)
			if errors.Is(err, badger.ErrConflict) {
				s.publicationMetric("analysis_conflicts", 1)
				conflicts++
				if conflicts >= 3 {
					return errAnalysisConflictBudget
				}
				continue
			}
			if err == nil {
				// Observation order is committed. Waiting for the selector's read
				// snapshot must not retain exclusive observation ownership.
				s.trapMu.Unlock()
				locked = false
				refresh := time.Now()
				s.refreshOriginReadView()
				s.publisherDuration("analysis_refresh_wait", time.Since(refresh))
			}
			return err
		}
	})
	if errors.Is(err, badger.ErrTxnTooBig) || errors.Is(err, errAnalysisConflictBudget) {
		// Preserve previously supported records whose separate mutations fit.
		// Continuous admissions also cannot starve completed deliveries. The
		// combined transaction has rolled back before taking this path.
		if errors.Is(err, errAnalysisConflictBudget) {
			s.publicationMetric("analysis_conflict_fallbacks", 1)
		} else {
			s.publicationMetric("analysis_size_fallbacks", 1)
		}
		return s.accumulateSequential(ctx, id, c, links)
	}
	return blocked, err
}

func (s *Store) accumulateSequential(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	if err := s.OutcomeAnalysis(ctx, id, c, links); err != nil {
		return false, err
	}
	blocked, err := s.ObserveGateway(ctx, c, links)
	if err != nil {
		return false, err
	}
	var adversarial features.Adversarial
	if c.LoadPermissive(features.AdversarialField, &adversarial) && adversarial.Structure != nil {
		if _, err := s.ObserveTrap(ctx, *adversarial.Structure); err != nil {
			return false, err
		}
	}
	return blocked, nil
}
