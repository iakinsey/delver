package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"net/url"

	"github.com/cockroachdb/pebble/v2"
)

type legacyFutureRevisit struct {
	Work         Work
	Due          int64
	Origins      []int64
	NormalPinned bool
}

// Import future obligations independently of completed-record retention. A
// missing terminal record remains explicitly unavailable, rather than gaining
// a fabricated completion time or being admitted before its recorded deadline.
func (s *SpineStore) importFutureRevisits(ctx context.Context, identity string, rows []legacyFutureRevisit) error {
	if identity == "" || len(identity) > 256 || len(rows) < 1 || len(rows) > 128 || s.lifecyclePolicy.Load() == nil {
		return errors.New("configured bounded future revisit import required")
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if len(raw) > maximumPageEventBytes {
		return errors.New("future revisit import exceeds bounded metadata size")
	}
	digest := sha256.Sum256(raw)
	id := sha256.Sum256([]byte(identity))
	receipt := []byte(fmt.Sprintf("lifecycle/revisit-import/%x", id))
	var refs []string
	for _, row := range rows {
		if row.Due < 1 || row.Work.URL == "" || row.Work.Depth < 0 || row.Work.Hops < 0 || len(row.Origins) > 128 {
			return errors.New("invalid future revisit metadata")
		}
		canonical, _, e := report.Normalize(row.Work.URL)
		parsed, parseErr := url.Parse(canonical)
		if e != nil || parseErr != nil || canonical != row.Work.URL || row.Work.Origin != parsed.Scheme+"://"+parsed.Host || row.Work.Site != site.Key(canonical) {
			return errors.New("invalid future revisit URL ownership")
		}

		refs = append(refs, row.Work.URL, row.Work.Source, row.Work.Scope)
		refs = append(refs, nativeMetadataURLs(row.Work.Extra, row.Work.LastError, row.Work.RequestID, row.Work.MessageID)...)
	}
	return s.policy.GuardMany(refs, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
			previous, e := s.preparedURLValue(v, receipt)
			if e != nil {
				return e
			}
			if len(previous) > 0 {
				if !bytes.Equal(previous, digest[:]) {
					return errors.New("future revisit replay changed input")
				}
				return errSpineAlreadyCommitted
			}
			for _, input := range rows {
				if e = ctx.Err(); e != nil {
					return e
				}
				if !s.buckets[readyBucket(input.Work.Site, 4096)] {
					return ErrFenced
				}
				key := lifecycleRecordKey(input.Work.URL)
				value, e := s.preparedURLValue(v, key)
				if e != nil {
					return e
				}
				row := terminalWorkState{Version: 1, Identity: fmt.Sprintf("legacy-future-%x", sha256.Sum256([]byte(input.Work.URL))), FutureOnly: true, DetailsExpired: true, DedupExpired: true, Work: input.Work}
				if len(value) > 0 {
					if e = json.Unmarshal(value, &row); e != nil {
						return e
					}
					if row.Version != 1 || row.Work.URL != input.Work.URL {
						return errors.New("future revisit primary identity mismatch")
					}
				}
				if row.CompletedAt >= input.Due || row.Excluded {
					continue
				}
				if row.RevisitAt > 0 {
					if e = b.Delete(lifecycleIndexKey('r', row.RevisitAt, row.Work.URL), nil); e != nil {
						return e
					}
				}
				// The old due record retains the request even when terminal details have
				// expired. Canonical URL ownership and source receipts remain unchanged.
				work := input.Work
				due := input.Due
				if len(value) > 0 && (!row.DetailsExpired || row.ImportedRevisitDue > 0) {
					if betterPath(row.Work, work) {
						work = row.Work
					}
					mergeRepeatedClass(&work, row.Work, input.Work)
				}
				if row.ImportedRevisitDue > 0 {
					due = min(due, row.ImportedRevisitDue)
				}
				origins, overflow := mergeFutureOrigins(row.ImportedOrigins, input.Origins)
				if input.NormalPinned || overflow {
					work.Repeated = false
					work.RepeatedExempt = false
				}
				if row.FutureOnly {
					row.Identity = fmt.Sprintf("legacy-future-%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%d", input.Work.URL, due))))
				}
				if e = s.prepareLifecycleReceipt(v, b, input.Work.URL); e != nil {
					return e
				}
				row.Work = work
				row.ImportedOrigins = origins
				row.ImportedRevisitDue = due
				row.RevisitAt = 0
				if p := s.lifecyclePolicy.Load(); p.RevisitAfter > 0 {
					row.RevisitAt = due
				}
				value, e = json.Marshal(row)
				if e != nil {
					return e
				}
				if e = preparedURLSet(v, b, key, value); e != nil {
					return e
				}
				if row.RevisitAt > 0 {
					if e = b.Set(lifecycleIndexKey('r', row.RevisitAt, row.Work.URL), []byte(row.Identity), nil); e != nil {
						return e
					}
				}
			}
			if e = s.requirePreparedFormat(v, b, 26); e != nil {
				return e
			}
			return preparedURLSet(v, b, receipt, digest[:])
		}}).err
	})
}

// Match the legacy provenance bound: overflowing an origin set pins normal
// scheduling rather than allowing incomplete evidence to demote the request.
func mergeFutureOrigins(a, b []int64) ([]int64, bool) {
	out := make([]int64, 0, min(128, len(a)+len(b)))
	seen := make(map[int64]bool, len(a)+len(b))
	overflow := false
	for _, group := range [][]int64{a, b} {
		for _, id := range group {
			if seen[id] {
				continue
			}
			seen[id] = true
			if len(out) < 128 {
				out = append(out, id)
			} else {
				overflow = true
			}
		}
	}
	return out, overflow
}
