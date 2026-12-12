package frontier

import (
	"errors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// Keep allowed destinations while preventing a delayed admission snapshot from
// recreating references already removed by protection cleanup. GuardMany joins
// every remaining reference before the write, closing the policy-change race.
func (s *Store) admissionReferences(r *message.FetcherRequest, checks ...map[string]error) ([]string, error) {
	refs := []string{r.URI}
	for _, ref := range []*string{&r.Origin, &r.ScopeRoot} {
		if *ref == "" {
			continue
		}
		var err error
		known := false
		if len(checks) > 0 {
			err, known = checks[0][*ref]
		}
		if !known {
			err = s.policy.Check(*ref)
			if len(checks) > 0 {
				checks[0][*ref] = err
			}
		}
		if errors.Is(err, protection.ErrBlocked) {
			*ref = ""
		} else if err != nil {
			return nil, err
		}
		if *ref != "" {
			refs = append(refs, *ref)
		}
	}
	return refs, nil
}

// Deduplication is per write only; GuardMany rechecks the current policy under
// its lock, so cached preparation checks never replace the authoritative fence.
func uniqueAdmissionReferences(refs []string) []string {
	seen := make(map[string]bool, len(refs))
	out := refs[:0]
	for _, ref := range refs {
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}
