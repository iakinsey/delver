package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

type detectorDeliveryReceipt struct {
	URI            string `json:"uri"`
	EffectiveURI   string `json:"effective_uri,omitempty"`
	Digest         string `json:"digest"`
	Completed      uint8  `json:"completed"`
	GatewayBlocked bool   `json:"gateway_blocked"`
}

type preparedNativeEvidence struct {
	canonical, uri, effective, key, digest string
	profile                                repetition.Profile
	reason                                 string
	gateway                                *frontier.GatewayObservation
	observation                            *trap.Observation
	refs                                   []string
	metadataIDs                            map[string]int64
	owner                                  Owner
	preparationKeys                        []string
	recordRepeated                         bool
}

// AccumulateEvidence retains the worker's synchronous delivery contract.
func (d *Detector) AccumulateEvidence(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs, recordRepeated bool) (bool, error) {
	if d.trapCatalog != nil && d.lab.groupEvidence.Load() {
		return false, errors.New("resident family ownership cannot use legacy grouped preparations")
	}
	prepared, err := d.prepareNativeEvidence(ctx, id, c, links, recordRepeated)
	if err != nil {
		return false, err
	}
	if d.lab.groupEvidence.Load() {
		return d.coalescePreparedEvidence(ctx, prepared)
	}
	results, err := d.accumulatePreparedEvidence(ctx, []preparedNativeEvidence{prepared})
	if err != nil {
		return false, err
	}
	return results[0], nil
}

func (d *Detector) prepareNativeEvidence(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs, recordRepeated bool) (out preparedNativeEvidence, err error) {
	out, err = prepareEvidenceInput(ctx, d.analyzer, d.policy, id, c, links, recordRepeated)
	if err != nil {
		return out, err
	}
	profile, reason, gateway, observation := out.profile, out.reason, out.gateway, out.observation
	uri := out.canonical
	metadataIDs, err := d.lab.prepareMetadataIDs(ctx, c.URI, c.EffectiveURI, profile.URI)
	if err != nil {
		return out, err
	}
	d.lab.manifestMu.Lock()
	owner, err := d.lab.manifest.RouteCanonicalSite(site.Key(uri))
	d.lab.manifestMu.Unlock()
	if err != nil {
		return out, err
	}
	// Coordinate preparation only for deliveries sharing mutable counters or
	// structural lookup bands. Independent physical shards and bands remain parallel;
	// no physical writer is held during expensive analysis.
	preparationKeys := []string{fmt.Sprintf("prepare/evidence/shard/%d", owner.Shard)}
	addStructure := func(namespace string, signature []uint64) {
		for _, band := range trap.BandPrefixes(namespace, signature) {
			preparationKeys = append(preparationKeys, "prepare/evidence/"+string(band))
		}
	}
	if recordRepeated && reason == "" {
		addStructure("repeated/band/", profile.Structure)
	}
	if observation != nil {
		addStructure("trap/band/", observation.Signature)
	}
	if gateway != nil {
		preparationKeys = append(preparationKeys, "prepare/evidence/gateway/"+gateway.ID)
	}
	out.metadataIDs, out.owner, out.preparationKeys = metadataIDs, owner, preparationKeys
	return out, nil
}

func (d *Detector) applyPreparedEvidence(tx *evidenceTransaction, p preparedNativeEvidence) (blocked, changed bool, err error) {
	return applyEvidenceObservation(d.analyzer, tx, p, d.lab.measureEvidence)
}

// A group reuses one prepared transaction, while retaining a distinct durable
// receipt and result for each input. No caller acknowledges before all effects
// have committed. A size failure before durable intent publication is safe to
// retry through the single-delivery path.
func (d *Detector) accumulatePreparedEvidence(ctx context.Context, inputs []preparedNativeEvidence) ([]bool, error) {
	if len(inputs) == 0 || len(inputs) > 4 {
		return nil, errors.New("evidence group requires 1–4 deliveries")
	}
	results := make([]bool, len(inputs))
	var preparationKeys, refs []string
	metadataIDs := map[string]int64{}
	identities := make([][2]string, len(inputs))
	for i, p := range inputs {
		preparationKeys = append(preparationKeys, p.preparationKeys...)
		refs = append(refs, p.refs...)
		identities[i] = [2]string{p.key, p.digest}
		for uri, id := range p.metadataIDs {
			if _, present := metadataIDs[uri]; !present {
				metadataIDs[uri] = id
			}
		}
	}
	operationID := inputs[0].key
	if len(inputs) > 1 {
		raw, err := json.Marshal(identities)
		if err != nil {
			return nil, err
		}
		operationID = fmt.Sprintf("evidence-group/%x", sha256.Sum256(raw))
	}
	sort.Strings(preparationKeys)
	unlocks := make([]func(), 0, len(preparationKeys))
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()
	started := time.Now()
	for i, key := range preparationKeys {
		if i > 0 && key == preparationKeys[i-1] {
			continue
		}
		unlock, err := d.lab.lockOperationContext(ctx, key)
		if err != nil {
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	d.lab.measureEvidence("evidence_serial_wait", started)
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d.lab.closed.Load() || d.lab.fenced.Load() {
			return nil, ErrStaleOwner
		}
		prep := d.lab.prepareEvidence(inputs[0].owner)
		prep.trapCatalog = d.trapCatalog
		prep.enableVersionReads()
		prep.metadataIDs = metadataIDs
		prep.minimumSites = d.analyzer.Repeated.MinimumSites
		tx := prep.transaction(ctx, operationID, d.analyzer.Epoch)
		changed := false
		var err error
		for i, p := range inputs {
			var applied bool
			results[i], applied, err = d.applyPreparedEvidence(tx, p)
			changed = changed || applied
			if err != nil {
				break
			}
		}
		if err != nil {
			prep.Close()
			if errors.Is(err, ErrReadChanged) {
				continue
			}
			return nil, err
		}
		if !changed {
			prep.Close()
			return results, nil
		}
		commit := time.Now()
		if err = tx.Seal(); err == nil {
			err = tx.buffer.Flush(ctx)
		}
		if err != nil {
			prep.Close()
			if errors.Is(err, ErrReadChanged) {
				continue
			}
			return nil, err
		}
		operation, err := prep.plan(operationID, refs)
		if err != nil {
			prep.Close()
			if errors.Is(err, ErrReadChanged) {
				continue
			}
			return nil, err
		}
		err = d.lab.commitCheckedOperation(ctx, operation, d.policy)
		prep.finishTrapLeases(err == nil)
		prep.Close()
		d.lab.measureEvidence("evidence_commit", commit)
		if errors.Is(err, ErrReadChanged) {
			continue
		}
		if err == nil && len(inputs) > 1 {
			if observer := d.lab.observer.Load(); observer != nil {
				observer.Counter("publication_analysis_group_batches", 1)
				observer.Counter("publication_analysis_group_records", int64(len(inputs)))
			}
		}
		return results, err
	}
	return nil, ErrReadChanged
}
