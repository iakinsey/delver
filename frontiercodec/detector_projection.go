package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

// ProjectRepeated transfers one bounded owner-local outbox page to the retained
// report revision owner. That owner's per-delivery receipt makes a crash between
// databases replayable. Report writes retain their existing Writer interface.
func (d *Detector) ProjectRepeated(ctx context.Context, metadata *frontier.Store, w repetition.Writer) error {
	if w == nil {
		return ctx.Err()
	}
	if metadata == nil {
		return errors.New("report revision owner required")
	}
	d.projectionMu.Lock()
	defer d.projectionMu.Unlock()
	d.lab.manifestMu.Lock()
	owners := append([]Owner(nil), d.lab.manifest.Owners...)
	source := d.lab.manifest.SourceSHA256
	d.lab.manifestMu.Unlock()
	first := int(d.projectionNext.Add(1)-1) % len(owners)
	for turn := range owners {
		owner := owners[(first+turn)%len(owners)]
		var rows []Record
		if err := d.lab.WithReadView(ctx, owner, func(r Reader) error {
			var err error
			rows, err = r.Scan(ctx, []byte("native/evidence-outbox/"), nil, 32)
			return err
		}); err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		deliveries := make([]frontier.RepeatedProjectionDelivery, 0, len(rows))
		for _, row := range rows {
			var update repetition.Update
			if err := json.Unmarshal(row.Value, &update); err != nil {
				return err
			}
			// Local commit order orders exact-host updates. Families can span owners:
			// hydrate their current summary rather than projecting an older absolute
			// count after another owner's newer count. No page bodies are loaded.
			if err := d.read(ctx, func(tx *evidenceTransaction) error {
				for i, old := range update.Families {
					raw, err := tx.familyFields("repeated/family/"+old.ID, "id", "epoch", "representative", "sites", "support_sites", "confirmed", "exempt", "observations", "measurements")
					if err == frontier.ErrEvidenceMissing {
						update.Families[i] = repetition.Family{ID: old.ID, Epoch: d.analyzer.Epoch}
						continue
					}
					if err != nil {
						return err
					}
					var current repetition.Family
					if err = json.Unmarshal(raw, &current); err != nil {
						return err
					}
					update.Families[i] = current
				}
				return nil
			}); err != nil {
				return err
			}
			digest := familyHash(append(append([]byte(nil), row.Key...), row.Value...))
			deliveries = append(deliveries, frontier.RepeatedProjectionDelivery{ID: fmt.Sprintf("native/%s/%d/%s", source, owner.Shard, row.Key), InputDigest: digest, Update: update})
		}
		if err := metadata.AppendRepeatedProjections(ctx, deliveries); err != nil {
			return err
		}
		if err := metadata.FlushRepeated(ctx, w); err != nil {
			return err
		}
		return d.lab.withProjectionAcknowledgment(owner, rows, func(e Engine) error {
			changes := make([]Mutation, 0, len(rows))
			for _, row := range rows {
				actual, err := e.Get(ctx, row.Key)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if !bytes.Equal(actual, row.Value) {
					return ErrReadChanged
				}
				changes = append(changes, Mutation{Record: Record{Key: row.Key}, Delete: true})
			}
			if len(changes) == 0 {
				return nil
			}
			return e.Commit(ctx, changes)
		})
	}
	return metadata.FlushRepeated(ctx, w)
}

func (d *Detector) hasRepeatedProjection(ctx context.Context) (bool, error) {
	d.lab.manifestMu.Lock()
	owners := append([]Owner(nil), d.lab.manifest.Owners...)
	d.lab.manifestMu.Unlock()
	for _, owner := range owners {
		found := false
		err := d.lab.WithReadView(ctx, owner, func(r Reader) error {
			rows, err := r.Scan(ctx, []byte("native/evidence-outbox/"), nil, 1)
			found = len(rows) > 0
			return err
		})
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}
