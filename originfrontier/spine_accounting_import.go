package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func (i *nativeURLReceiptImporter) Import(ctx context.Context, rows []report.URLReceipt) error {
	if len(rows) < 1 || len(rows) > 128 {
		return errors.New("legacy URL import batch must contain1–128 receipts")
	}
	rows = append([]report.URLReceipt(nil), rows...)
	refs := []string{}
	for n, r := range rows {
		if n > 0 && bytes.Compare(rows[n-1].Key[:], r.Key[:]) >= 0 {
			return errors.New("legacy URL import must be strictly ordered")
		}
		if i.selector.matches(r.Host, append([]byte{'U'}, r.Key[:]...)) {
			return errors.New("blocked legacy URL receipt cannot be imported")
		}
		refs = append(refs, site.HTTPURL(r.Host))
	}
	var guard func(int) error
	guard = func(at int) error {
		if at < len(refs) {
			return i.store.policy.GuardOrigin(refs[at], func() error { return guard(at + 1) })
		}
		if err := i.fence(); err != nil {
			return err
		}
		return i.store.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
			if err := i.fence(); err != nil {
				return err
			}
			cursorKey := []byte("native-url/import/" + i.id)
			prior, err := i.store.preparedURLValue(v, cursorKey)
			if err != nil {
				return err
			}
			replay := len(prior) > 0 && bytes.Compare(prior, rows[len(rows)-1].Key[:]) >= 0
			if len(prior) > 0 && !replay && bytes.Compare(rows[0].Key[:], prior) <= 0 {
				return errors.New("partially overlapping URL import batch")
			}
			observations := make([]nativeURLObservation, 0, len(rows))
			for n := range rows {
				row := &rows[n]
				raw, err := i.store.preparedURLValue(v, append([]byte{'U'}, row.Key[:]...))
				if err != nil {
					return err
				}
				if len(raw) > 0 {
					var r nativeURLReceipt
					if err = json.Unmarshal(raw, &r); err != nil {
						return err
					}
					if r.Host != row.Host || r.Responded != row.Visited || r.KnownAt != 0 || r.VisitedAt != 0 {
						return errors.New("legacy import conflicts with native observations")
					}
				} else if replay {
					return errors.New("replayed URL import receipt missing")
				}
				observations = append(observations, nativeURLObservation{Legacy: row})
			}
			if replay {
				return errSpineAlreadyCommitted
			}
			if err = i.store.prepareURLObservationsAt(v, b, observations, 0, nil); err != nil {
				return err
			}
			if err = preparedURLSet(v, b, cursorKey, rows[len(rows)-1].Key[:]); err != nil {
				return err
			}
			return i.store.requireFormat(b, 9)
		}}).err
	}
	return guard(0)
}
