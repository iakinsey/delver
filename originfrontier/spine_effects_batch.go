package originfrontier

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

var errNativeEffectsBatchBounds = errors.New("native effects batch exceeds bounds")

// CommitEffectsBatch durably delivers already-available routing parts to one
// physical owner. Each part retains its own receipt, independent of the other
// parts sharing this commit. Callers must retain source work until this returns
// successfully. This primitive does not enable asynchronous routing by itself.
func (s *SpineStore) CommitEffectsBatch(ctx context.Context, inputs []NativeEffects) ([]ReportEffect, error) {
	if len(inputs) == 0 || len(inputs) > 128 {
		return nil, errors.New("bounded native effects batch required")
	}
	requests := make([]spineRequest, 0, len(inputs))
	outputs := make([]*ReportEffect, 0, len(inputs))
	var refs []string
	identities := make(map[string]bool, len(inputs))
	work, rows, size := 0, 0, 0
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if identities[input.Identity] {
			return nil, errors.New("duplicate native effects identity within batch")
		}
		identities[input.Identity] = true
		request, locations, output, err := s.prepareNativeEffects(input)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		work += request.nativeWork
		rows += request.nativeRows
		size += len(raw)
		if work > nativeCommitWorkBudget || rows > 512 || size > maximumPageEventBytes-(32<<10) {
			return nil, errNativeEffectsBatchBounds
		}
		requests = append(requests, request)
		outputs = append(outputs, output)
		refs = append(refs, locations...)
	}
	err := s.guardNativePolicy(refs, func() error {
		for _, request := range requests {
			s.countNativeInput(request)
		}
		// Composite receipts keep an independent owner turn; ordinary grouping
		// admits only a single disjoint receipt key per request.
		return s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
			changed := false
			for _, request := range requests {
				if err := ctx.Err(); err != nil {
					return err
				}
				err := request.apply(view, batch)
				if errors.Is(err, errSpineAlreadyCommitted) {
					continue
				}
				if err != nil {
					return err
				}
				changed = true
				if len(batch.Repr()) > maximumPageEventBytes-(32<<10) {
					return errNativeEffectsBatchBounds
				}
			}
			if !changed {
				return errSpineAlreadyCommitted
			}
			return nil
		}}).err
	})
	if err != nil {
		return nil, err
	}
	results := make([]ReportEffect, len(outputs))
	for i, output := range outputs {
		results[i] = *output
	}
	return results, nil
}
