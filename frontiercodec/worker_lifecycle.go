package frontiercodec

import (
	"errors"

	"github.com/iakinsey/delver/protection"
)

// Health exposes sticky uncertain-write failures through the existing runtime
// resource health interface. A failed shard must not look like an idle frontier.
func (s *WorkerStore) Health() string {
	if err := s.HealthError(); err != nil {
		return err.Error()
	}
	if s.evidence != nil {
		return s.evidence.Health()
	}
	return ""
}

// SetProtection is constructor-time worker-ecosystem wiring. The mutable policy
// owns revision synchronization; callers must not replace it while workers run.
// A nil value cannot disable the protection required by this prototype.
func (s *WorkerStore) SetProtection(p *protection.Policy) {
	if p == nil {
		return
	}
	s.policy = p
	if s.detector != nil {
		s.detector.policy = p
	}
	if s.evidence != nil {
		s.evidence.SetProtection(p)
	}
}
func (s *WorkerStore) Close() error {
	var evidenceErr error
	if s.evidence != nil {
		evidenceErr = s.evidence.Close()
	}
	return errors.Join(evidenceErr, s.lab.Close())
}
