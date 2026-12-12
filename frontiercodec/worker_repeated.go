package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/iakinsey/delver/repetition"
)

func (s *WorkerStore) RepeatedAdmissionShare() int {
	if s.params.RepeatedPages == nil || s.params.RepeatedPages.Mode != "deprioritize" {
		return 0
	}
	return s.params.RepeatedPages.AdmissionShare
}

// The turn counter is additive across owners. Acknowledgments update only the
// URL's physical shard; a restart reads a bounded set of committed counters.
// Migration must import the captured historical turn before activating workers.
func (s *WorkerStore) RepeatedDispatchStep() (uint64, error) {
	started := time.Now()
	defer func() { s.measurePhase("native_select_turn", started) }()
	s.lab.manifestMu.Lock()
	owners := append([]Owner(nil), s.lab.manifest.Owners...)
	s.lab.manifestMu.Unlock()
	var total uint64
	if s.evidence != nil {
		var err error
		total, err = s.evidence.RepeatedDispatchStep()
		if err != nil {
			return 0, err
		}
	}
	for _, owner := range owners {
		err := s.lab.WithReadView(context.Background(), owner, func(r Reader) error {
			raw, err := r.Get(context.Background(), []byte("native/repeated-dispatch-step"))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			var n uint64
			if err = json.Unmarshal(raw, &n); err != nil {
				return err
			}
			if math.MaxUint64-total < n {
				return errors.New("repeated dispatch counter overflow")
			}
			total += n
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
func incrementNative(ctx context.Context, b *bufferedEngine, key string) error {
	raw, err := b.Get(ctx, []byte(key))
	var n uint64
	if err == nil {
		if err = json.Unmarshal(raw, &n); err != nil {
			return err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if n == math.MaxUint64 {
		return errors.New("native counter overflow")
	}
	raw, err = json.Marshal(n + 1)
	if err != nil {
		return err
	}
	return b.Commit(ctx, []Mutation{{Record: Record{[]byte(key), raw}}})
}
func (s *WorkerStore) FlushRepeated(ctx context.Context, w repetition.Writer) error {
	if s.evidence == nil {
		return ctx.Err()
	}
	if s.detector != nil {
		return s.detector.ProjectRepeated(ctx, s.evidence, w)
	}
	return s.evidence.FlushRepeated(ctx, w)
}

func (s *WorkerStore) DrainRepeatedProjection(ctx context.Context, w repetition.Writer) error {
	if w == nil || s.evidence == nil {
		return ctx.Err()
	}
	if s.detector != nil {
		for {
			pending, err := s.detector.hasRepeatedProjection(ctx)
			if err != nil {
				return err
			}
			if !pending {
				break
			}
			if err := s.FlushRepeated(ctx, w); err != nil {
				return err
			}
		}
	}
	return s.evidence.DrainRepeatedProjection(ctx, w)
}
