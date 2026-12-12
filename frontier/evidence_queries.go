package frontier

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/site"

	"github.com/dgraph-io/badger/v3"
)

// EnableEvidenceOwner wires an isolated metadata-only detector store. It uses
// committed MVCC views and the existing packed trap codec independently of URL
// catalog activation. The ordinary legacy resource does not enable this mode.
func (s *Store) EnableEvidenceOwner() {
	s.evidenceOwnerEnabled.Store(true)
	s.refreshOriginReadView()
}

func (s *Store) EvidenceTrapExcluded(ctx context.Context, raw string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	excluded := false
	err := s.boundedReadView(func(tx *badger.Txn) error { excluded = s.trapBlocked(tx, raw); return ctx.Err() })
	return excluded, err
}

// EvidenceSource returns the existing repeated-page identity, distinct from a
// native URL ID. An unavailable source stays zero under the retained policy.
func (s *Store) EvidenceSource(ctx context.Context, raw string) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	mode := s.repeatedSettings().Mode
	if mode == "off" {
		return 0, false, nil
	}
	var id int64
	var repeated bool
	err := s.boundedReadView(func(tx *badger.Txn) error {
		cache := newRepeatedClassifier(s, tx)
		var err error
		id, err = cache.reference(raw)
		if err != nil || id == 0 {
			return err
		}
		if mode == "deprioritize" {
			repeated, err = cache.source(id)
		}
		return err
	})
	return id, repeated, err
}

// ClassifyEvidenceCandidate keeps the legacy provenance rules available to the
// isolated URL-store prototype. The caller must recheck protection and its URL
// generation at the authoritative write; this read is only prepared evidence.
func (s *Store) ClassifyEvidenceCandidate(ctx context.Context, c Candidate, incoming string) (Candidate, error) {
	if err := ctx.Err(); err != nil {
		return c, err
	}
	if prepared, pure := independentEvidence(c, incoming, s.repeatedSettings().Mode); pure {
		return prepared, nil
	}
	err := s.boundedReadView(func(tx *badger.Txn) error {
		cache := newRepeatedClassifier(s, tx)
		if err := s.mergeRepeatedOrigins(&c, incoming, cache); err != nil {
			return err
		}
		if c.Terminal == 0 {
			var err error
			c.Repeated, err = s.candidateRepeated(tx, c, cache)
			return err
		}
		return nil
	})
	return c, err
}

// HasEvidenceReceipts gates upgrades of isolated native analysis ownership.
// Existing receipt identities cannot be renamed without reconciling replay.
func (s *Store) HasEvidenceReceipts(ctx context.Context) (found bool, err error) {
	err = s.view(func(tx *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		prefix := []byte("trap/evidence-receipt/")
		it.Seek(prefix)
		found = it.ValidForPrefix(prefix)
		return ctx.Err()
	})
	return
}

// EvidenceTrapExclusions shares one bounded committed view across a discovery
// pass. These are admission hints; publication still checks current exclusions.
func (s *Store) EvidenceTrapExclusions(ctx context.Context, uris []string) ([]bool, error) {
	if len(uris) > 128 {
		return nil, fmt.Errorf("trap lookup exceeds 128 records")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]bool, len(uris))
	if len(uris) == 0 {
		return out, nil
	}
	err := s.boundedReadView(func(tx *badger.Txn) error {
		known := map[string]bool{}
		for i, uri := range uris {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := site.Key(uri)
			blocked, ok := known[key]
			if !ok {
				blocked = s.trapBlocked(tx, uri)
				known[key] = blocked
			}
			out[i] = blocked
		}
		return nil
	})
	return out, err
}
