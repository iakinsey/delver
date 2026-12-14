package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
)

var errCompactFamilyCleanupPending = errors.New("compact family cleanup pending")
var errCompactEvidenceUpgrade = errors.New("legacy compact evidence prototype requires explicit migration")

func (s *SpineStore) compactCleanupWriteMatcher(match func(string) bool) func(string) bool {
	return func(raw string) bool {
		if match(raw) {
			return true
		}
		// Sanitizers also visit JSON field names and other ordinary strings.
		// Policy.Match rejects invalid request URLs; that does not make those
		// metadata strings quarantined destinations.
		if _, err := protection.NormalizeDestination(raw); err != nil {
			return false
		}
		return len(s.policy.Match(raw)) > 0
	}
}

// Version 14 adds retirement that preserves a sanitized trap checkpoint.
// Prior experimental evidence must not be silently resumed with new semantics.
func (s *SpineStore) validateCompactEvidenceVersion(ctx context.Context, view *spineView) error {
	raw, err := s.preparedURLValue(view, []byte("format"))
	if err != nil {
		return err
	}
	if version, valid := spineFormatVersion(raw); valid && version >= 14 {
		return nil
	}
	rows, err := (spineEvidenceReader{store: s, view: view}).Scan(ctx, nil, nil, 1)
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		return errCompactEvidenceUpgrade
	}
	return nil
}

// Called in the same owner preparation that would publish family changes.
// Durable per-family targets fence reconstruction without a frontier-wide lock.
func (s *SpineStore) checkCompactFamilyCleanup(view *spineView, rows []codec.Mutation) error {
	seen := map[string]bool{}
	for _, row := range rows {
		if !bytes.HasPrefix(row.Key, []byte("family/")) {
			continue
		}
		parts := strings.SplitN(string(row.Key), "/", 3)
		if len(parts) != 3 || len(parts[1]) != 64 {
			return errors.New("invalid compact family namespace")
		}
		if seen[parts[1]] {
			continue
		}
		seen[parts[1]] = true
		job, err := s.preparedURLValue(view, spineEvidenceKey([]byte("native/family-cleanup/"+parts[1])))
		if err != nil {
			return err
		}
		if len(job) > 0 {
			return errCompactFamilyCleanupPending
		}
	}
	return nil
}

func (s *SpineStore) applyCompactCleanup(view *spineView, batch *pebble.Batch, rows []codec.Mutation) error {
	if len(rows) > 128 {
		return errors.New("compact cleanup exceeds transaction record bound")
	}
	size := 0
	for _, row := range rows {
		size += len(row.Key) + len(row.Value)
		if size > maximumPageEventBytes-(32<<10) {
			return errors.New("compact cleanup exceeds byte budget")
		}
		if row.Delete && (bytes.HasPrefix(row.Key, []byte("trap/pattern-hold/")) || bytes.HasPrefix(row.Key, []byte("trap/survey-hold/"))) {
			prior, e := s.preparedURLValue(view, spineEvidenceKey(row.Key))
			if e != nil {
				return e
			}
			if len(prior) > 0 {
				var h patternHold
				if e = json.Unmarshal(prior, &h); e != nil {
					return e
				}
				if h.Survey {
					*view = setSurveyPatternHeld(*view, h.Origin, h.Pattern, false)
				} else {
					*view = setPatternHeld(*view, h.Origin, h.Pattern, false)
				}
			}
		}
		raw := row.Value
		if row.Delete {
			raw = nil
		}
		if err := preparedURLSet(view, batch, spineEvidenceKey(row.Key), raw); err != nil {
			return err
		}
	}
	return s.requireFormat(batch, 14)
}

// Cleanup can retain sanitized metadata for unrelated destinations. Hold the
// ordinary protection write barrier through Sync so a concurrent quarantine
// cannot be undone by that replacement. Deletions remain admissible.
func (s *SpineStore) submitCompactCleanup(ctx context.Context, prepare func(*spineView) ([]codec.Mutation, error)) error {
	fence := s.policy.WriteFence()
	var refs []string
	return s.submit(ctx, spineRequest{
		commitGuard: func(commit func() error) error {
			return s.policy.GuardMany(refs, func() error {
				if err := fence(); err != nil {
					return err
				}
				return commit()
			})
		},
		apply: func(view *spineView, batch *pebble.Batch) error {
			if err := s.validateCompactEvidenceVersion(ctx, view); err != nil {
				return err
			}
			rows, err := prepare(view)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return errSpineAlreadyCommitted
			}
			refs, err = codec.CompactMutationWriteReferences(rows)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return s.applyCompactCleanup(view, batch, rows)
		},
	}).err
}

// The workspace cleanup operation must select the family before calling this
// primitive. It does not expand targets, infer neighbors, or report full purge.
func (s *SpineStore) beginCompactFamilyRemoval(ctx context.Context, key, expected string, signature []uint64) ([]byte, error) {
	signature = append([]uint64(nil), signature...)
	var job []byte
	err := s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
		target, err := codec.PrepareCompactFamilyRemovalTarget(ctx, spineEvidenceReader{store: s, view: view}, key, expected, signature)
		if err != nil {
			return nil, err
		}
		job = bytes.Clone(target.JobKey)
		return target.Mutations, nil
	})
	return job, err
}

func (s *SpineStore) removeCompactFamilyPass(ctx context.Context, jobKey []byte) (int, bool, error) {
	jobKey = bytes.Clone(jobKey)
	var pass codec.CompactFamilyRemovalPass
	err := s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
		var err error
		pass, err = codec.PrepareCompactFamilyRemovalPass(ctx, spineEvidenceReader{store: s, view: view}, jobKey)
		if err != nil {
			return nil, err
		}
		return pass.Mutations, nil
	})
	if err != nil {
		return 0, false, err
	}
	protection.CleanupScanned(ctx, int64(pass.Scanned))
	return pass.Scanned, pass.Complete, nil
}

// The existing workspace operation owns the progress cursor. Failed/ambiguous
// commits return no advanced cursor, so replay can safely repeat a pass. This
// ordinary-record participant is not a substitute for family or URL cleanup.
func (s *SpineStore) cleanCompactDetectorPass(ctx context.Context, cursor codec.CompactDetectorCursor, match func(string) bool, verify bool) (codec.CompactDetectorRemovalPass, error) {
	var pass codec.CompactDetectorRemovalPass
	prepare := func(view *spineView) error {
		if err := s.validateCompactEvidenceVersion(ctx, view); err != nil {
			return err
		}
		var err error
		writeMatch := s.compactCleanupWriteMatcher(match)
		pass, err = codec.PrepareCompactDetectorRemovalPassWithWriteMatch(ctx, spineEvidenceReader{store: s, view: view}, cursor, match, writeMatch, verify)
		return err
	}
	if verify {
		view, err := s.acquireSpineView(true)
		if err != nil {
			return codec.CompactDetectorRemovalPass{}, err
		}
		defer view.reader.release()
		if err := prepare(view); err != nil {
			return codec.CompactDetectorRemovalPass{}, err
		}
		return pass, nil
	}
	err := s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
		if err := prepare(view); err != nil {
			return nil, err
		}
		return pass.Mutations, nil
	})
	if err != nil {
		return codec.CompactDetectorRemovalPass{}, err
	}
	return pass, nil
}
