package frontier

import (
	"context"
	"errors"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// Keep capacity-deferred records and routing continuations in the original
// acknowledgment window, without making them defeat batching for ready work.
// A repeated URL consumes headroom once; every provenance/path update remains.
func capacityAdmissionWindow(entries []discoveryEntry, hosts map[string]int, available int, known map[string]bool) ([]discoveryEntry, int) {
	remaining := map[string]int{}
	for k, v := range hosts {
		remaining[k] = v
	}
	planned := map[string]bool{}
	rows := make([]discoveryEntry, 0, len(entries))
	for _, e := range entries {
		if e.stale || e.parked || e.excluded {
			continue
		}
		if admissionEntryNeedsSlot(e, known) && !planned[e.request.URI] {
			if remaining[e.host] <= 0 {
				continue
			}
			if available <= 0 {
				continue
			}
			available--
			remaining[e.host]--
			planned[e.request.URI] = true
		}
		rows = append(rows, e)
	}
	return rows, len(entries)
}

// Any authoritative rejection rolls back the whole batch, then the existing
// per-record path handles its records. admitTx may write before rejecting.
func (s *Store) batchAdmissions(ctx context.Context, entries []discoveryEntry) (map[string]bool, error) {
	if len(entries) < 2 {
		return nil, nil
	}
	uris := make([]string, 0, len(entries))
	references := map[string]error{}
	for n := range entries {
		e := &entries[n]
		if e.request.Depth < 0 || e.request.Hops < 0 {
			return nil, nil
		}
		uri, err := Normalize(e.request.URI, "")
		if err != nil || uri != e.request.URI {
			return nil, nil
		}
		if err := s.policy.Check(e.request.URI); err != nil {
			return nil, nil
		}
		if util.URLFileExcluded(e.request.URI, s.params.ExcludedExtensions) {
			return nil, nil
		}
		refs, err := s.admissionReferences(&e.request, references)
		if err != nil {
			return nil, err
		}
		uris = append(uris, refs...)
	}
	results := map[string]bool{}
	err := s.policy.GuardMany(uniqueAdmissionReferences(uris), func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.checkDisk(); err != nil {
			return err
		}
		return s.update(func(tx *badger.Txn) error {
			cache := newRepeatedClassifier(s, tx)
			for _, e := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				used := false
				if err := s.admitTx(tx, e.request, &used, cache); err != nil {
					return err
				}
				results[e.key] = used
			}
			return nil
		})
	})
	if err != nil {
		if errors.Is(err, ErrCapacity) || errors.Is(err, ErrRejected) || errors.Is(err, ErrTrapExcluded) || errors.Is(err, badger.ErrTxnTooBig) {
			reason := "capacity"
			switch {
			case errors.Is(err, ErrRejected):
				reason = "budget"
			case errors.Is(err, ErrTrapExcluded):
				reason = "trap"
			case errors.Is(err, badger.ErrTxnTooBig):
				reason = "size"
			}
			s.publicationMetric("admission_fallback_"+reason, 1)
			s.publicationMetric("admission_fallback_records", int64(len(entries)))
			return nil, nil
		}
		// Policy changes are rechecked by the ordinary path.
		if errors.Is(err, protection.ErrBlocked) || errors.Is(err, protection.ErrChanged) {
			return nil, nil
		}
		return nil, err
	}
	return results, nil
}

// Presence alone does not prove headroom is unnecessary: a better traversal
// path can reopen a completed URL. Preserve per-entry intent when one receipt
// carries several paths for the same URL.
func admissionEntryNeedsSlot(e discoveryEntry, admitted map[string]bool) bool {
	if admitted[e.request.URI] {
		return false
	}
	if e.capacityKnown {
		return e.needsSlot
	}
	return true
}

type admissionCandidate struct {
	Terminal        int64  `json:"terminal"`
	State           string `json:"state"`
	ExclusionPolicy string `json:"exclusion_policy"`
	Request         struct {
		Depth int `json:"depth"`
		Hops  int `json:"hops"`
	} `json:"request"`
}

func (s *Store) classifyAdmissionCapacity(tx *badger.Txn, e *discoveryEntry, admitted map[string]bool) error {
	e.capacityKnown = true
	e.needsSlot = true
	var c admissionCandidate
	err := s.readCandidate(tx, e.request.URI, &c)
	if err == badger.ErrKeyNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	admitted[e.request.URI] = c.Terminal == 0
	if c.Terminal == 0 {
		e.needsSlot = false
		return nil
	}
	if c.State == "excluded" {
		e.needsSlot = c.ExclusionPolicy != s.exclusionPolicy
		return nil
	}
	e.needsSlot = c.State != "failed" && c.State != "dedup" && e.request.BetterTraversalThan(message.FetcherRequest{Depth: c.Request.Depth, Hops: c.Request.Hops})
	return nil
}
