package originfrontier

import (
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
)

// ReferencedObjects participates in the application's existing startup orphan
// reconciliation. Native outboxes own fetched objects until downstream transfer;
// failed deliveries retain them for explicit retry. Retained URL history and
// page bodies are never scanned. Callers already conservatively abort orphan
// collection when any queue cannot enumerate its durable references.
func (q *PagedQueue) ReferencedObjects() ([]types.UUID, error) {
	if q.pageClosing.Load() {
		return nil, ErrClosed
	}
	seen := map[types.UUID]bool{}
	var refs []types.UUID
	for _, backend := range q.backends {
		native, ok := backend.(*SpinePageBackend)
		if !ok {
			return nil, errors.New("object-reference inventory requires native durable outboxes")
		}
		view, err := native.Store.acquireView()
		if err != nil {
			return nil, err
		}
		err = func() error {
			defer view.reader.release()
			if view.Frozen {
				return ErrFenced
			}
			for _, prefix := range []byte{'d', 'f'} {
				it, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey(prefix, 1), UpperBound: spineKey(prefix, 1<<56)})
				if err != nil {
					return err
				}
				err = func() error {
					defer it.Close()
					for it.First(); it.Valid(); it.Next() {
						if len(it.Key()) != 10 || len(it.Value()) > maximumPageEventBytes {
							return errors.New("invalid native object-reference record")
						}
						objects, err := queue.ReferencedObjectsInPayload(it.Value())
						if err != nil {
							return err
						}
						for _, key := range objects {
							if !seen[key] {
								seen[key] = true
								refs = append(refs, key)
							}
						}
					}
					return it.Error()
				}()
				if err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil {
			return nil, err
		}
	}
	return refs, nil
}
