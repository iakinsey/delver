package frontier

import (
	"context"
	"fmt"

	"github.com/dgraph-io/badger/v3"
)

// EvidenceInput is one bounded, prepared provenance decision. It belongs to internal
// resource integration, not a message or interface between workers.
type EvidenceInput struct {
	Candidate Candidate
	Incoming  string
}
type EvidenceRevision struct {
	store       *Store
	version     uint64
	independent bool
}
type PreparedEvidence struct {
	Candidate Candidate
	Revision  EvidenceRevision
}

// Current validates the last published committed evidence version without
// acquiring the shared read transaction or a family/URL writer lock.
func (r EvidenceRevision) Current() bool {
	if r.store == nil {
		return false
	}
	if r.independent {
		return true
	}
	current := r.store.originViews.published.Load()
	return current != nil && current.version == r.version
}

func independentEvidence(c Candidate, incoming, mode string) (Candidate, bool) {
	if mode == "off" {
		if c.Terminal == 0 {
			c.Repeated = false
		}
		return c, true
	}
	if c.NormalPinned || incoming == "" {
		c.NormalPinned = true
		if c.Terminal == 0 {
			c.Repeated = false
		}
		return c, true
	}
	if c.Terminal != 0 && incoming == c.Request.Origin {
		return c, true
	}
	return c, false
}

// PrepareEvidenceBatch uses the existing classifier and one bounded read view.
// Decoded source/family evidence is shared only within this batch. Callers must
// validate both this revision and their authoritative URL state before commit.
func (s *Store) PrepareEvidenceBatch(ctx context.Context, inputs []EvidenceInput) ([]PreparedEvidence, error) {
	if len(inputs) > 128 {
		return nil, fmt.Errorf("evidence batch exceeds 128 records")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mode := s.repeatedSettings().Mode
	out := make([]PreparedEvidence, len(inputs))
	var pending []int
	for i, input := range inputs {
		if c, pure := independentEvidence(input.Candidate, input.Incoming, mode); pure {
			out[i] = PreparedEvidence{c, EvidenceRevision{store: s, independent: true}}
		} else {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	if !s.evidenceOwnerEnabled.Load() && !s.originCatalogSelected.Load() {
		return nil, fmt.Errorf("committed evidence owner required for prepared classification")
	}
	err := s.boundedReadView(func(tx *badger.Txn) error {
		cache := newRepeatedClassifier(s, tx)
		for _, i := range pending {
			if err := ctx.Err(); err != nil {
				return err
			}
			c := inputs[i].Candidate
			// Bound shared decoding to a small cache or the existing single-record
			// provenance vector, whichever is larger. Eviction changes no decisions.
			cache = cache.ForCandidate(len(c.Origins))
			if c.Origins != nil {
				c.Origins = append(make([]int64, 0, len(c.Origins)), c.Origins...)
			}
			if err := s.mergeRepeatedOrigins(&c, inputs[i].Incoming, cache); err != nil {
				return err
			}
			if c.Terminal == 0 {
				var err error
				c.Repeated, err = s.candidateRepeated(tx, c, cache)
				if err != nil {
					return err
				}
			}
			out[i] = PreparedEvidence{c, EvidenceRevision{store: s, version: tx.ReadTs()}}
		}
		return nil
	})
	return out, err
}
