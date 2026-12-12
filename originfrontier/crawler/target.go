package crawler

import (
	"context"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// DiscoveryTarget is private worker wiring. Fetch workers and queue contracts
// remain unchanged; a target may be the scheduler itself or its queue view.
type DiscoveryTarget interface {
	Discover(context.Context, []message.FetcherRequest, bool) (int, error)
	ProtectionPolicy() *protection.Policy
	ExcludedExtensions() []string
}

func (s *Service) ProtectionPolicy() *protection.Policy { return s.policy }
func (s *Service) ExcludedExtensions() []string         { return s.extensions }
