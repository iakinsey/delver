package frontier

import (
	"context"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

const GatewayRepresentativeLimit = 5
const gatewayRepresentatives = GatewayRepresentativeLimit
const gatewayReason = "duplicate_gateway_structure_and_destination"

type GatewayCluster = trap.GatewayCluster

// ObserveGateway checks successful analysis from both seeds and discoveries.
// One distinct normalized destination must account for every usable link.
func (s *Store) ObserveGateway(ctx context.Context, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	p := s.params.Traps
	if p == nil || !p.Enabled || !c.Success || c.HTTPCode < 200 || c.HTTPCode >= 300 {
		return false, nil
	}
	var blocked bool
	err := s.policy.GuardMany([]string{c.URI, c.EffectiveURI}, func() error {
		var e error
		blocked, e = s.observeGateway(ctx, c, links)
		return e
	})
	return blocked, err
}

func (s *Store) observeGateway(ctx context.Context, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	mutation, err := s.prepareGatewayMutation(ctx, c, links)
	if err != nil || mutation == nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var blocked bool
	err = s.update(func(tx *badger.Txn) error { var e error; blocked, e = mutation(tx); return e })
	return blocked, err
}

func (s *Store) prepareGatewayMutation(ctx context.Context, c message.CompositeAnalysis, links features.URIs) (func(*badger.Txn) (bool, error), error) {
	observation, err := PrepareGatewayObservation(ctx, c, links, s.params.Traps, s.policy)
	if err != nil || observation == nil {
		return nil, err
	}
	analyzer := s.evidenceAnalyzer()
	return func(tx *badger.Txn) (bool, error) {
		return analyzer.ObserveGateway(s.detectorTransaction(tx), *observation)
	}, nil
}
