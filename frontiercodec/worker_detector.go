package frontiercodec

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/site"
)

func (s *WorkerStore) evidenceTrapExcluded(ctx context.Context, uri string) (bool, error) {
	if s.detector != nil {
		return s.detector.EvidenceTrapExcluded(ctx, uri)
	}
	if s.evidence != nil {
		return s.evidence.EvidenceTrapExcluded(ctx, uri)
	}
	return false, ctx.Err()
}
func (s *WorkerStore) evidenceTrapExclusions(ctx context.Context, uris []string) ([]bool, error) {
	if s.detector != nil {
		return s.detector.EvidenceTrapExclusions(ctx, uris)
	}
	if s.evidence != nil {
		return s.evidence.EvidenceTrapExclusions(ctx, uris)
	}
	return make([]bool, len(uris)), ctx.Err()
}
func (s *WorkerStore) evidenceSource(ctx context.Context, uri string) (int64, bool, error) {
	if s.detector != nil {
		return s.detector.EvidenceSource(ctx, uri)
	}
	if s.evidence != nil {
		return s.evidence.EvidenceSource(ctx, uri)
	}
	return 0, false, ctx.Err()
}

// Trap decisions belong to the same canonical-site owner as URL mutations.
// Check them in that authoritative writer transaction; never re-enter a native
// snapshot or cross-shard classifier while a physical URL writer is held.
func nativeTrapExcluded(ctx context.Context, r Reader, uri string) (bool, error) {
	key := site.Key(uri)
	if _, err := r.Get(ctx, []byte("trap/allow/"+key)); err == nil {
		return false, nil
	} else if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	if _, err := r.Get(ctx, []byte("trap/blocked/"+key)); err == nil {
		return true, nil
	} else if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	return false, nil
}
