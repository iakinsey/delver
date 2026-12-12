package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

type PendingClassProgress struct {
	Cursor           uint64
	Scanned, Changed int
	Done             bool
}

// ReclassifyPendingPage prepares one active page outside the shard owner, then
// commits its new classes against the same payload. The caller checkpoints the
// returned cursor only after success. Replaying an interrupted turn is safe;
// completed/deleted pages remain completed and retained history is never read.
func (s *SpineStore) ReclassifyPendingPage(ctx context.Context, after uint64, choose func(Work) (repeated, exempt bool, err error)) (PendingClassProgress, error) {
	out := PendingClassProgress{Cursor: after}
	if choose == nil || after >= 1<<56 {
		return out, errors.New("bounded pending-class cursor and policy required")
	}
	view, err := s.acquireView()
	if err != nil {
		return out, err
	}
	iter := view.Pages.Root().Iterator()
	iter.SeekLowerBound(spineKey('h', after+1))
	_, value, found := iter.Next()
	if !found {
		view.reader.release()
		out.Done = true
		return out, ctx.Err()
	}
	page := value.(SpinePage)
	raw, closer, err := view.reader.Get(spineKey('p', page.Sequence))
	if err != nil {
		view.reader.release()
		return out, err
	}
	expected := sha256.Sum256(raw)
	work, err := decodePage(raw)
	closer.Close()
	view.reader.release()
	if err != nil {
		return out, err
	}
	if len(work) != page.Count {
		return out, errors.New("pending-class page/header mismatch")
	}
	fence := s.policy.WriteFence()
	refs := make([]string, 0, len(work)*3)
	for i := range work {
		if err := ctx.Err(); err != nil {
			return PendingClassProgress{Cursor: after}, err
		}
		w := &work[i]
		refs = append(refs, w.URL, w.Source, w.Scope)
		if pageSlotDone(page.Completed, i) || w.URL == "" {
			continue
		}
		out.Scanned++
		repeated, exempt, err := choose(*w)
		if err != nil {
			return PendingClassProgress{Cursor: after}, err
		}
		if repeated && exempt {
			return PendingClassProgress{Cursor: after}, errors.New("conflicting pending classes")
		}
		if repeated != w.Repeated || exempt != w.RepeatedExempt {
			w.Repeated, w.RepeatedExempt = repeated, exempt
			out.Changed++
		}
	}
	out.Cursor = page.Sequence
	if out.Changed == 0 {
		return out, ctx.Err()
	}
	encoded, err := encodePage(work)
	if err != nil {
		return PendingClassProgress{Cursor: after}, err
	}
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if err := fence(); err != nil {
				return err
			}
			return commit()
		})
	}, apply: func(view *spineView, batch *pebble.Batch) error {
		value, found := view.Pages.Get(spineKey('h', page.Sequence))
		if !found {
			out.Changed = 0
			return errSpineAlreadyCommitted
		}
		current := value.(SpinePage)
		raw, closer, err := view.reader.Get(spineKey('p', page.Sequence))
		if err != nil {
			return err
		}
		actual := sha256.Sum256(raw)
		closer.Close()
		if actual != expected {
			return errReadyCacheChanged
		}
		projected := rebuildSpinePage(current, work)
		header, err := json.Marshal(projected)
		if err != nil {
			return err
		}
		if err := batch.Set(spineKey('p', page.Sequence), encoded, nil); err != nil {
			return err
		}
		if err := batch.Set(spineKey('h', page.Sequence), header, nil); err != nil {
			return err
		}
		*view = spineRemove(*view, current)
		*view = spineInsert(*view, projected)
		if err := s.restoreNativeOriginStates(view, projected.Refs); err != nil {
			return err
		}
		return s.requirePreparedFormat(view, batch, 21)
	}}).err
	if err != nil {
		return PendingClassProgress{Cursor: after}, err
	}
	return out, nil
}
