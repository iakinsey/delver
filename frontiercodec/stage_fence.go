package frontiercodec

import (
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"slices"
)

// A fence belongs to one bounded staging transaction. The policy still admits
// and releases each synchronous write independently. Only repeated matching of
// the identical immutable reference set is reused; policy changes invalidate it.
func preparedDiscoveryFence(policy *protection.Policy) func([]message.FetcherRequest, func() error) error {
	var bound []string
	var guard func(func() error) error
	return func(rows []message.FetcherRequest, commit func() error) error {
		refs := make([]string, 0, len(rows)*3)
		for _, row := range rows {
			refs = append(refs, row.URI, row.Origin, row.ScopeRoot)
		}
		if guard == nil {
			bound = slices.Clone(refs)
			guard = policy.PrepareWriteGuard(bound)
		}
		if slices.Equal(bound, refs) {
			return guard(commit)
		}
		// A future caller may introduce additional references. Never extend a cached
		// decision implicitly or omit the policy check for that different set.
		return policy.GuardMany(refs, commit)
	}
}
