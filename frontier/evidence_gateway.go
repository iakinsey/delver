package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// GatewayObservation contains only the existing structure/destination identity.
// The resource checks protection before preparation and around durable writes.
type GatewayObservation struct{ Site, Destination, ID string }

func PrepareGatewayObservation(ctx context.Context, c message.CompositeAnalysis, links features.URIs, settings *trap.Settings, policy *protection.Policy) (*GatewayObservation, error) {
	p := settings
	if p == nil || !p.Enabled || !c.Success || c.HTTPCode < 200 || c.HTTPCode >= 300 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base := c.EffectiveURI
	if base == "" {
		base = c.URI
	}
	host := site.Key(base)
	// A redirect does not establish the source host's page structure.
	if host == "" || host != site.Key(c.URI) {
		return nil, nil
	}
	destination := ""
	for _, link := range links {
		target, err := Normalize(link, base)
		if err != nil {
			continue
		}
		if site.Key(target) == host || (destination != "" && target != destination) {
			return nil, nil
		}
		destination = target
	}
	if destination == "" {
		return nil, nil
	}
	if e := policy.Check(destination); e != nil {
		if e == protection.ErrBlocked {
			// Skip this family observation, not the source's other discoveries.
			return nil, nil
		}
		return nil, e
	}
	var a features.Adversarial
	if !c.LoadPermissive(features.AdversarialField, &a) || a.Structure == nil {
		return nil, nil
	}
	o := a.Structure
	if o.Site != host || o.Tokens < 5 || len(o.Signature) != 64 {
		return nil, nil
	}
	signature, err := json.Marshal(o.Signature)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("%x", sha256.Sum256(append(append(signature, 0), destination...)))
	return &GatewayObservation{Site: host, Destination: destination, ID: id}, nil
}

func (s EvidenceAnalyzer) ObserveGateway(tx EvidenceTransaction, observation GatewayObservation) (bool, error) {
	p := s.Traps
	if p == nil || !p.Enabled {
		return false, nil
	}
	host, destination, id := observation.Site, observation.Destination, observation.ID
	clusterKey := "trap/gateway/" + id
	memberKey := "trap/gateway-member/" + host + "/" + id
	exclusionKey := "trap/blocked/" + host
	blocked := false
	err := func() error {
		var cluster GatewayCluster
		if err := tx.Read(clusterKey, &cluster); err != nil && err != ErrEvidenceMissing {
			return err
		}
		var representative bool
		switch err := tx.Exists([]byte(memberKey)); err {
		case nil:
			if err := tx.Read(memberKey, &representative); err != nil {
				return err
			}
		case ErrEvidenceMissing:
			cluster.Destination = destination
			cluster.Members++
			representative = len(cluster.Representatives) < gatewayRepresentatives
			if representative {
				cluster.Representatives = append(cluster.Representatives, host)
			}
			if err := tx.Write(memberKey, representative); err != nil {
				return err
			}
			if err := tx.Write(clusterKey, cluster); err != nil {
				return err
			}
		default:
			return err
		}
		if representative || !p.Automatic {
			return nil
		}
		if err := tx.Exists([]byte("trap/allow/" + host)); err != ErrEvidenceMissing {
			return err
		}
		var previous TrapDecision
		if err := tx.Read(exclusionKey, &previous); err != ErrEvidenceMissing {
			blocked = err == nil && previous.Reason == gatewayReason && previous.Family == id
			return err
		}
		blocked = true
		cluster.Suppressed++
		if err := tx.Write(clusterKey, cluster); err != nil {
			return err
		}
		return tx.Write(exclusionKey, TrapDecision{Site: host, Family: id, At: s.now().UTC(),
			Samples: 1, Similarity: 1, CrossSiteLinks: 1, Reason: gatewayReason, Settings: *p})
	}()
	return blocked, err
}
