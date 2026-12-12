package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"sort"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

type nativeAccountingSelector struct {
	matcher   *protection.Matcher
	hashes    [][32]byte
	active    *nativeAccountingSelector
	fence     func() error
	domains   []string
	locations []string
	covered   bool
}
type nativeAccountingSelectorKey struct{}

func newNativeAccountingSelector(entries []protection.Entry, targets []protection.Target) (*nativeAccountingSelector, error) {
	s := &nativeAccountingSelector{matcher: protection.NewMatcher(entries, targets)}
	for _, e := range entries {
		if e.Domain {
			s.domains = append(s.domains, e.Value)
			continue
		}
		uri, _, err := report.Normalize(e.Value)
		if err != nil {
			return nil, err
		}
		s.hashes = append(s.hashes, sha256.Sum256([]byte(uri)))
		s.locations = append(s.locations, uri)
	}
	for _, t := range targets {
		s.domains = append(s.domains, t.Site)
	}
	sort.Slice(s.hashes, func(i, j int) bool { return bytes.Compare(s.hashes[i][:], s.hashes[j][:]) < 0 })
	return s, nil
}
func (s *nativeAccountingSelector) matches(host string, key []byte) bool {
	if s.matcher.MatchesDomain(host) {
		return true
	}
	if len(key) != 33 || key[0] != 'U' {
		return false
	}
	h := key[1:]
	at := sort.Search(len(s.hashes), func(i int) bool { return bytes.Compare(s.hashes[i][:], h) >= 0 })
	return at < len(s.hashes) && bytes.Equal(s.hashes[at][:], h)
}
func withNativeAccountingTargets(ctx context.Context, entries []protection.Entry, targets []protection.Target) (context.Context, *nativeAccountingSelector, error) {
	s, err := newNativeAccountingSelector(entries, targets)
	if err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, nativeAccountingSelectorKey{}, s), s, nil
}

// These optional administrative capabilities preserve the worker/queue contract.
// Explicit entries let cleanup match legacy URL hashes without inventing URLs.
func (q *PagedQueue) PurgeProtection(ctx context.Context, entries []protection.Entry, targets []protection.Target) error {
	ctx, s, err := withNativeAccountingTargets(ctx, entries, targets)
	if err != nil {
		return err
	}
	if err = q.prepareAccountingSelector(s); err != nil {
		return err
	}
	if err = q.PurgeMatching(ctx, s.matcher.Matches); err != nil {
		return err
	}
	for _, backend := range q.backends {
		if native, ok := backend.(*SpinePageBackend); ok {
			if err = native.Store.drainURLRemovals(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}
func (q *PagedQueue) VerifyProtection(ctx context.Context, entries []protection.Entry, targets []protection.Target) error {
	ctx, s, err := withNativeAccountingTargets(ctx, entries, targets)
	if err != nil {
		return err
	}
	if err = q.prepareAccountingSelector(s); err != nil {
		return err
	}
	return q.VerifyNoMatches(ctx, s.matcher.Matches)
}

// An importer pins the exact policy and bounded source order. A policy change
// aborts further batches; partially imported data never activates the selector.
type nativeURLReceiptImporter struct {
	store    *SpineStore
	id       string
	fence    func() error
	selector *nativeAccountingSelector
}

func (s *SpineStore) newURLReceiptImporter(id, expectedPolicy string) (*nativeURLReceiptImporter, error) {
	if id == "" || len(id) > 256 || len(nativeMetadataURLs(id)) != 0 {
		return nil, errors.New("stable URL import identity required")
	}
	if s.policy == nil || s.policy.DestinationDigest() != expectedPolicy {
		return nil, errors.New("URL import policy mismatch")
	}
	policy := s.policy.RecoveryPolicy()
	selector, err := newNativeAccountingSelector(policy.Entries, policy.Targets)
	if err != nil {
		return nil, err
	}
	return &nativeURLReceiptImporter{store: s, id: id, fence: s.policy.WriteFence(), selector: selector}, nil
}

func (q *PagedQueue) prepareAccountingSelector(s *nativeAccountingSelector) error {
	if q.options.Policy == nil {
		return errors.New("protection policy required")
	}
	p := q.options.Policy.RecoveryPolicy()
	active, err := newNativeAccountingSelector(p.Entries, p.Targets)
	if err != nil {
		return err
	}
	s.active = active
	s.fence = q.options.Policy.WriteFence()
	s.covered = true
	for _, host := range s.domains {
		if !active.matcher.MatchesDomain(host) {
			s.covered = false
		}
	}
	for _, uri := range s.locations {
		if !active.matcher.Matches(uri) {
			s.covered = false
		}
	}
	return nil
}
