package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"net/url"

	"github.com/cockroachdb/pebble/v2"
)

type lifecycleTerminalImport struct {
	Identity                         string
	Work                             Work
	At                               int64
	Failed, Excluded, DetailsExpired bool
}

// A migration cursor advances only after this bounded synchronous transaction.
// Legacy terminal timestamps are retained; importing is never a new fetch.
func (s *SpineStore) importLifecycleTerminals(ctx context.Context, rows []lifecycleTerminalImport) error {
	if len(rows) < 1 || len(rows) > 128 || s.lifecyclePolicy.Load() == nil {
		return errors.New("configured bounded lifecycle import required")
	}
	var refs []string
	for _, row := range rows {
		canonical, _, e := report.Normalize(row.Work.URL)
		uri, parseErr := url.Parse(canonical)
		if e != nil || parseErr != nil || canonical != row.Work.URL || row.Work.Origin != uri.Scheme+"://"+uri.Host || row.Work.Site != site.Key(canonical) || !s.buckets[readyBucket(row.Work.Site, 4096)] || row.Work.Depth < 0 || row.Work.Hops < 0 {
			return errors.New("invalid terminal migration ownership")
		}
		if row.Identity == "" || len(row.Identity) > 256 || len(nativeMetadataURLs(row.Identity, row.Work.MessageID, row.Work.RequestID)) > 0 || row.At < 1 {
			return errors.New("terminal migration identity and timestamp required")
		}
		refs = append(refs, row.Work.URL, row.Work.Source, row.Work.Scope)
		refs = append(refs, nativeMetadataURLs(row.Work.Extra, row.Work.LastError)...)
	}
	return s.policy.GuardMany(refs, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			changed := false
			for _, input := range rows {
				if e := ctx.Err(); e != nil {
					return e
				}
				policy := *s.lifecyclePolicy.Load()
				if input.Excluded || input.DetailsExpired {
					policy.RevisitAfter = 0
				}
				e := s.prepareTerminalState(v, batch, input.Identity, input.Work, input.At, input.Failed, input.Excluded, policy, 0)
				if errors.Is(e, errSpineAlreadyCommitted) {
					continue
				}
				if e != nil {
					return e
				}
				changed = true
				if input.DetailsExpired {
					key := lifecycleRecordKey(input.Work.URL)
					raw, e := s.preparedURLValue(v, key)
					if e != nil {
						return e
					}
					var row terminalWorkState
					if e = json.Unmarshal(raw, &row); e != nil {
						return e
					}
					if row.DetailsUntil != 0 {
						if e = batch.Delete(lifecycleIndexKey('d', row.DetailsUntil, row.Work.URL), nil); e != nil {
							return e
						}
					}
					row.DetailsUntil = 0
					row.DetailsExpired = true
					row.Work = Work{URL: row.Work.URL, Origin: row.Work.Origin, Site: row.Work.Site}
					raw, e = json.Marshal(row)
					if e != nil {
						return e
					}
					if e = preparedURLSet(v, batch, key, raw); e != nil {
						return e
					}
				}
			}
			if !changed {
				return errSpineAlreadyCommitted
			}
			return nil
		}}).err
	})
}
