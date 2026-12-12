package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

type evidenceReceipt struct {
	URI            string `json:"uri"`
	EffectiveURI   string `json:"effective_uri,omitempty"`
	Digest         string `json:"digest"`
	Completed      uint8  `json:"completed"`
	GatewayBlocked bool   `json:"gateway_blocked"`
}

// AccumulateEvidence reuses the existing detectors without taking ownership of
// URL outcomes. The isolated sharded prototype owns those outcomes separately.
// Each delivery's evidence effects and receipt commit together; a replay cannot
// append another trap observation after a partial downstream acknowledgment.
// recordRepeated comes from the durable URL-outcome receipt. The existing
// outcome path does not record repeated-page evidence for an ignored outcome
// or an attempt moved to retry_wait. Reconstructing this from Success would
// change classification after retries. This is not yet sharded evidence.
func (s *Store) AccumulateEvidence(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs, recordRepeated bool) (bool, error) {
	if id == "" {
		return false, fmt.Errorf("evidence delivery identity required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	uri, err := Normalize(c.URI, "")
	if err != nil {
		return false, err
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
	var adversarial features.Adversarial
	var observation *trap.Observation
	if c.LoadPermissive(features.AdversarialField, &adversarial) && adversarial.Structure != nil {
		o := *adversarial.Structure
		observation = &o
	}
	trapEnabled := observation != nil && s.params.Traps != nil && s.params.Traps.Enabled && len(observation.Signature) == 64 && observation.Tokens >= 5
	refs := []string{c.URI, c.EffectiveURI}
	if trapEnabled {
		refs = append(refs, observation.URI, site.HTTPURL(observation.Site))
	}
	// Configuration epochs belong to the receipt identity: a deliberate new
	// analysis under changed detector settings is not a retry of the old one.
	epoch := repeatedDigest(struct {
		Repeated repetition.Settings
		Trap     *trap.Settings
	}{settings, s.params.Traps})
	key := fmt.Sprintf("trap/evidence-receipt/%s/%x", site.Key(uri), sha256.Sum256([]byte(id+"\x00"+epoch)))
	input, err := json.Marshal(struct {
		Analysis       message.CompositeAnalysis
		Links          features.URIs
		RecordRepeated bool
	}{c, links, recordRepeated})
	if err != nil {
		return false, err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(input))
	blocked := false
	run := func(mask uint8) error {
		return s.policy.GuardMany(refs, func() error {
			gateway, err := s.prepareGatewayMutation(ctx, c, links)
			if err != nil {
				return err
			}
			var filtered trap.Observation
			if trapEnabled {
				filtered = *observation
				filtered.Destinations = nil
				for _, destination := range observation.Destinations {
					if err := s.policy.Check(site.HTTPURL(destination)); errors.Is(err, protection.ErrBlocked) {
						continue
					} else if err != nil {
						return err
					}
					filtered.Destinations = append(filtered.Destinations, destination)
				}
			}
			serialWait := time.Now()
			s.trapMu.Lock()
			s.publisherDuration("evidence_serial_wait", time.Since(serialWait))
			locked := true
			defer func() {
				if locked {
					s.trapMu.Unlock()
				}
			}()
			for conflicts := 0; conflicts < 3; conflicts++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				tx := s.db.NewTransaction(true)
				var receipt evidenceReceipt
				err := read(tx, key, &receipt)
				if err == badger.ErrKeyNotFound {
					receipt = evidenceReceipt{URI: c.URI, EffectiveURI: c.EffectiveURI, Digest: digest}
					err = nil
				} else if err == nil && receipt.Digest != digest {
					err = fmt.Errorf("evidence delivery replay changed payload")
				}
				if err == nil && receipt.Completed&mask == mask {
					blocked = receipt.GatewayBlocked
					tx.Discard()
					return nil
				}
				if err == nil && mask&1 != 0 && receipt.Completed&1 == 0 {
					if settings.Mode != "off" && recordRepeated {
						prepare := time.Now()
						err = s.observeRepeated(tx, profile, reason, true, 0)
						if err == nil {
							err = s.recordRepeatedForward(tx, profile, true, 0)
						}
						s.publisherDuration("evidence_prepare_repeated", time.Since(prepare))
					}
					if err == nil {
						receipt.Completed |= 1
					}
				}
				if err == nil && mask&2 != 0 && receipt.Completed&2 == 0 {
					if gateway != nil {
						prepare := time.Now()
						receipt.GatewayBlocked, err = gateway(tx)
						s.publisherDuration("evidence_prepare_gateway", time.Since(prepare))
					}
					if err == nil {
						receipt.Completed |= 2
					}
				}
				if err == nil && mask&4 != 0 && receipt.Completed&4 == 0 {
					if trapEnabled {
						trapBlocked, changed := false, false
						prepare := time.Now()
						err = s.prepareTrapMutation(tx, filtered, &trapBlocked, &changed)
						s.publisherDuration("evidence_prepare_trap", time.Since(prepare))
					}
					if err == nil {
						receipt.Completed |= 4
					}
				}
				if err == nil {
					err = writeTTL(tx, key, receipt, time.Duration(s.params.Retention.DedupFor))
				}
				if err == nil {
					wait := time.Now()
					s.mu.Lock()
					s.publisherDuration("evidence_commit_wait", time.Since(wait))
					err = ctx.Err()
					if err == nil {
						commit := time.Now()
						err = tx.Commit()
						s.publisherDuration("evidence_commit", time.Since(commit))
					}
					s.mu.Unlock()
				}
				tx.Discard()
				if errors.Is(err, badger.ErrConflict) {
					continue
				}
				if err == nil {
					blocked = receipt.GatewayBlocked
					s.trapMu.Unlock()
					locked = false
					s.refreshOriginReadView()
				}
				return err
			}
			return errAnalysisConflictBudget
		})
	}
	err = run(7)
	if errors.Is(err, badger.ErrTxnTooBig) {
		// Keep previously supported large deliveries: roll back the combined
		// attempt, then checkpoint each existing detector phase atomically.
		for _, mask := range []uint8{1, 2, 4} {
			if err = run(mask); err != nil {
				break
			}
		}
	}
	return blocked, err
}
