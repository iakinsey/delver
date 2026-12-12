package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// Expiration consumes an exact due generation, never whichever record now
// happens to occupy the same URL. It changes no retained report URL counts.
func (s *SpineStore) ExpireTerminal(ctx context.Context, kind byte, expected terminalWorkState, now time.Time) error {
	if kind != 'd' && kind != 'u' || expected.Work.URL == "" || now.UnixNano() < 1 {
		return errors.New("detail or dedup expiry and positive timestamp required")
	}
	refs := []string{expected.Work.URL, expected.Work.Source, expected.Work.Scope}
	return s.policy.GuardMany(refs, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			return s.prepareExpireTerminal(v, batch, kind, expected, now)
		}}).err
	})
}

func (s *SpineStore) prepareExpireTerminal(v *spineView, batch *pebble.Batch, kind byte, expected terminalWorkState, now time.Time) error {

	if pending, e := s.preparedURLValue(v, lifecycleReconcileKey); e != nil {
		return e
	} else if len(pending) > 0 {
		return errSpineAlreadyCommitted
	}
	key := lifecycleRecordKey(expected.Work.URL)
	raw, err := s.preparedURLValue(v, key)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return errSpineAlreadyCommitted
	}
	var row terminalWorkState
	if err = json.Unmarshal(raw, &row); err != nil {
		return err
	}
	if row.Version != 1 || row.Work.URL != expected.Work.URL {
		return errors.New("invalid lifecycle expiry identity")
	}
	deadline := terminalIndexDeadlines(row)[kind]
	if row.Identity != expected.Identity || deadline == 0 || deadline != terminalIndexDeadlines(expected)[kind] {
		return errSpineAlreadyCommitted
	}
	if deadline > now.UnixNano() {
		return errors.New("lifecycle deadline has not elapsed")
	}
	if err = batch.Delete(lifecycleIndexKey(kind, deadline, row.Work.URL), nil); err != nil {
		return err
	}
	if kind == 'd' {
		row.DetailsExpired = true
		row.DetailsUntil = 0
		// Future revisits own their request metadata independently of terminal
		// detail retention, just as pending work cannot expire.
		if row.RevisitAt == 0 && row.ImportedRevisitDue == 0 {
			row.Work = Work{URL: row.Work.URL, Origin: row.Work.Origin, Site: row.Work.Site}
		}
	} else {
		row.DedupExpired = true
		row.DedupUntil = 0
	}
	if row.DetailsExpired && row.DedupExpired && row.RevisitAt == 0 && row.ImportedRevisitDue == 0 {
		primary, e := s.preparedURLValue(v, nativeURLKey(row.Work.URL))
		if e != nil {
			return e
		}
		if len(primary) > 0 {
			var receipt nativeURLReceipt
			if e = json.Unmarshal(primary, &receipt); e != nil {
				return e
			}
			if receipt.LifecycleObserved {
				return preparedURLSet(v, batch, key, nil)
			}
		}
	}
	raw, err = json.Marshal(row)
	if err != nil {
		return err
	}
	return preparedURLSet(v, batch, key, raw)
}

type terminalExpiry struct {
	Kind     byte
	Expected terminalWorkState
}

// Due expirations share one synchronous owner transaction. The generations are
// rechecked individually; a stale item cannot overwrite a newer observation.
func (s *SpineStore) ExpireTerminals(ctx context.Context, items []terminalExpiry, now time.Time) error {
	if len(items) < 1 || len(items) > 128 || now.UnixNano() < 1 {
		return errors.New("bounded terminal expiry required")
	}
	var refs []string
	for _, item := range items {
		if item.Kind != 'd' && item.Kind != 'u' || item.Expected.Work.URL == "" {
			return errors.New("invalid terminal expiry")
		}
		refs = append(refs, item.Expected.Work.URL, item.Expected.Work.Source, item.Expected.Work.Scope)
	}
	return s.policy.GuardMany(refs, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			changed := false
			for _, item := range items {
				if err := ctx.Err(); err != nil {
					return err
				}
				err := s.prepareExpireTerminal(v, batch, item.Kind, item.Expected, now)
				if errors.Is(err, errSpineAlreadyCommitted) {
					continue
				}
				if err != nil {
					return err
				}
				changed = true
			}
			if !changed {
				return errSpineAlreadyCommitted
			}
			return nil
		}}).err
	})
}
