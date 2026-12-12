package frontier

import (
	"errors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func (s *Store) publicationCandidateReady(request message.FetcherRequest, checks []func(message.FetcherRequest) (bool, error)) (bool, bool, error) {
	if len(checks) == 0 || checks[0] == nil {
		return true, false, nil
	}
	if err := s.policy.Check(request.URI); err != nil {
		if errors.Is(err, protection.ErrBlocked) {
			return false, false, nil
		}
		return false, false, err
	}
	ready, err := checks[0](request)
	return ready, !ready && err == nil, err
}
