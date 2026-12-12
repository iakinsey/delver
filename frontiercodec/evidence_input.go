package frontiercodec

// Shared detector preparation owns no Lab, scheduler, database or writer. Native
// shard owners can use the existing analysis semantics without constructing the
// rejected query-based resource or retaining any additional page bodies.
import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"time"
)

func prepareEvidenceInput(ctx context.Context, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy, id string, c message.CompositeAnalysis, links features.URIs, recordRepeated bool) (out preparedNativeEvidence, err error) {
	if id == "" {
		return out, errors.New("evidence delivery identity required")
	}
	uri, err := frontier.Normalize(c.URI, "")
	if err != nil {
		return out, err
	}
	if err = policy.Check(uri); err != nil {
		return out, err
	}
	if err = policy.Check(c.EffectiveURI); c.EffectiveURI != "" && err != nil {
		return out, err
	}
	settings := analyzer.Repeated
	epochRaw, err := json.Marshal(struct {
		Repeated repetition.Settings
		Trap     *trap.Settings
	}{settings, analyzer.Traps})
	if err != nil {
		return out, err
	}
	epoch := fmt.Sprintf("%x", sha256.Sum256(epochRaw))
	key := fmt.Sprintf("trap/evidence-receipt/%s/%x", site.Key(uri), sha256.Sum256([]byte(id+"\x00"+epoch)))
	input, err := json.Marshal(struct {
		Analysis       message.CompositeAnalysis
		Links          features.URIs
		RecordRepeated bool
	}{c, links, recordRepeated})
	if err != nil {
		return out, err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(input))
	var profile repetition.Profile
	var reason string
	if settings.Mode != "off" {
		profile, reason = repetition.Build(c, links, settings)
		if profile.Event == "" {
			profile.Event = id
		}
	}
	gateway, err := frontier.PrepareGatewayObservation(ctx, c, links, analyzer.Traps, policy)
	if err != nil {
		return out, err
	}
	var adversarial features.Adversarial
	var observation *trap.Observation
	refs := []string{c.URI, c.EffectiveURI}
	if c.LoadPermissive(features.AdversarialField, &adversarial) && adversarial.Structure != nil && analyzer.Traps != nil && analyzer.Traps.Enabled && len(adversarial.Structure.Signature) == 64 && adversarial.Structure.Tokens >= 5 {
		o := *adversarial.Structure
		o.Destinations = nil
		for _, destination := range adversarial.Structure.Destinations {
			if e := policy.Check(site.HTTPURL(destination)); errors.Is(e, protection.ErrBlocked) {
				continue
			} else if e != nil {
				return out, e
			}
			o.Destinations = append(o.Destinations, destination)
		}
		observation = &o
		refs = append(refs, o.URI, site.HTTPURL(o.Site))
	}
	return preparedNativeEvidence{canonical: uri, uri: c.URI, effective: c.EffectiveURI, key: key, digest: digest, profile: profile, reason: reason, gateway: gateway, observation: observation, refs: refs, recordRepeated: recordRepeated}, nil
}

func applyEvidenceObservation(analyzer frontier.EvidenceAnalyzer, tx *evidenceTransaction, p preparedNativeEvidence, observe func(string, time.Time)) (blocked, changed bool, err error) {
	if observe == nil {
		observe = func(string, time.Time) {}
	}
	receipt := detectorDeliveryReceipt{URI: p.uri, EffectiveURI: p.effective, Digest: p.digest}
	err = tx.Read(p.key, &receipt)
	if err != nil && err != frontier.ErrEvidenceMissing {
		return false, false, err
	}
	if receipt.Digest != p.digest {
		return false, false, errors.New("evidence delivery replay changed payload")
	}
	if receipt.Completed == 7 {
		return receipt.GatewayBlocked, false, nil
	}
	var format int
	err = tx.Read("native/detector-activated", &format)
	if err == frontier.ErrEvidenceMissing {
		err = tx.Write("native/detector-activated", 2)
	} else if err == nil && format != 2 {
		err = errors.New("unsupported native evidence activation")
	}
	if err != nil {
		return false, false, err
	}
	if receipt.Completed&1 == 0 && analyzer.Repeated.Mode != "off" && p.recordRepeated {
		started := time.Now()
		err = analyzer.ObserveRepeated(tx, p.profile, p.reason, true, 0)
		if err == nil {
			err = analyzer.RecordRepeatedForward(tx, p.profile, true, 0)
		}
		observe("evidence_prepare_repeated", started)
	}
	if err == nil {
		receipt.Completed |= 1
	}
	if err == nil && receipt.Completed&2 == 0 && p.gateway != nil {
		started := time.Now()
		receipt.GatewayBlocked, err = analyzer.ObserveGateway(tx, *p.gateway)
		observe("evidence_prepare_gateway", started)
	}
	if err == nil {
		receipt.Completed |= 2
	}
	if err == nil && receipt.Completed&4 == 0 && p.observation != nil {
		var blocked, changed bool
		// Trap advancement stages once per delivery, even when several stages
		// share one outer durable operation. Its replay receipt must not be the
		// group's shared identity.
		tx.trapOperation = p.key
		started := time.Now()
		err = analyzer.PrepareTrap(tx, *p.observation, &blocked, &changed)
		observe("evidence_prepare_trap", started)
	}
	if err == nil {
		receipt.Completed |= 4
		err = tx.Write(p.key, receipt)
	}
	return receipt.GatewayBlocked, true, err
}
