package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func (s *SpineStore) compactCleanupJob(ctx context.Context) ([]byte, error) {
	view, err := s.acquireSpineView(true)
	if err != nil {
		return nil, err
	}
	defer view.reader.release()
	if err := s.validateCompactEvidenceVersion(ctx, view); err != nil {
		return nil, err
	}
	rows, err := (spineEvidenceReader{store: s, view: view}).Scan(ctx, []byte("native/family-cleanup/"), nil, 1)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return bytes.Clone(rows[0].Key), nil
}

func (s *SpineStore) finishCompactFamilyCleanup(ctx context.Context, job []byte) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, done, err := s.removeCompactFamilyPass(ctx, job)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

type compactInspectionPass struct {
	next    []byte
	scanned int
	done    bool
	matched codec.CompactEvidenceInspection
}

func (s *SpineStore) inspectCompactEvidencePass(ctx context.Context, after []byte, match func(string) bool) (compactInspectionPass, error) {
	view, err := s.acquireSpineView(true)
	if err != nil {
		return compactInspectionPass{}, err
	}
	defer view.reader.release()
	if err := s.validateCompactEvidenceVersion(ctx, view); err != nil {
		return compactInspectionPass{}, err
	}
	reader := spineEvidenceReader{store: s, view: view}
	rows, err := reader.Scan(ctx, nil, after, 64)
	if err != nil {
		return compactInspectionPass{}, err
	}
	pass := compactInspectionPass{next: bytes.Clone(after), done: len(rows) < 64}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return compactInspectionPass{}, err
		}
		if bytes.HasPrefix(row.Key, []byte("native/family-cleanup/")) {
			return compactInspectionPass{}, errors.New("compact family cleanup is pending")
		}
		if bytes.HasPrefix(row.Key, []byte(analysisExpiryPrefix)) {
			if _, _, e := decodeCompletionExpiry(row.Key, row.Value); e != nil {
				return compactInspectionPass{}, e
			}
			pass.scanned++
			pass.next = bytes.Clone(row.Key)
			continue
		}
		if bytes.HasPrefix(row.Key, []byte(message.AnalysisCompletionPrefix)) {
			c, e := message.DecodeAnalysisCompletion(row.Value)
			if e != nil {
				return compactInspectionPass{}, e
			}
			if string(row.Key) != message.AnalysisCompletionPrefix+c.Key || c.CompletedAt == 0 {
				return compactInspectionPass{}, errors.New("invalid stored analysis completion")
			}
			pass.scanned++
			pass.next = bytes.Clone(row.Key)
			if match(c.URI) || c.EffectiveURI != "" && match(c.EffectiveURI) {
				pass.matched = codec.CompactEvidenceInspection{Matched: true, FamilyKey: string(row.Key), ExpectedDigest: fmt.Sprintf("%x", sha256.Sum256(row.Value))}
				pass.done = false
				return pass, nil
			}
			continue
		}
		inspection, err := codec.InspectCompactEvidenceRecord(ctx, reader, row, match)
		if err != nil {
			return compactInspectionPass{}, err
		}
		pass.scanned++
		pass.next = bytes.Clone(row.Key)
		if inspection.Matched {
			pass.matched = inspection
			pass.done = false
			return pass, nil
		}
	}
	return pass, nil
}

// CleanupCompactEvidence participates in the existing queue purge operation.
// It owns no new scheduler or worker interface. Each mutation uses the shard's
// existing command loop and synchronous commit; unrelated URL work can run
// between passes. Replaying the operation from zero is safe after interruption.
func (s *SpineStore) CleanupCompactEvidence(ctx context.Context, match func(string) bool, remove bool) error {
	if match == nil {
		return errors.New("immutable compact evidence matcher required")
	}
	if err := s.cleanTrapResident(ctx, match, remove); err != nil {
		return err
	}
	if found, err := s.hasCompactEvidence(ctx); err != nil {
		return err
	} else if !found {
		return nil
	}
	fence := s.policy.WriteFence()
	if remove {
		// Finish captured targets before evaluating any family again, even if
		// the current caller no longer encounters that family's original match.
		for {
			job, err := s.compactCleanupJob(ctx)
			if err != nil {
				return err
			}
			if len(job) == 0 {
				break
			}
			if err := s.finishCompactFamilyCleanup(ctx, job); err != nil {
				return err
			}
		}
		var cursor codec.CompactDetectorCursor
		for {
			if err := fence(); err != nil {
				return err
			}
			pass, err := s.cleanCompactDetectorPass(ctx, cursor, match, false)
			if err != nil {
				return err
			}
			protection.CleanupScanned(ctx, int64(pass.Scanned))
			cursor = pass.Cursor
			if pass.Complete {
				break
			}
		}
	}
	var after []byte
	for {
		if err := fence(); err != nil {
			return err
		}
		pass, err := s.inspectCompactEvidencePass(ctx, after, match)
		if err != nil {
			return err
		}
		protection.CleanupScanned(ctx, int64(pass.scanned))
		if pass.matched.Matched {
			if !remove {
				return errors.New("matching compact evidence remains")
			}
			if pass.matched.FamilyKey == "" {
				return errors.New("matching compact metadata lacks a cleanup participant")
			}
			selected := pass.matched
			if strings.HasPrefix(selected.FamilyKey, message.AnalysisCompletionPrefix) {
				err = s.submitCompactCleanup(ctx, func(v *spineView) ([]codec.Mutation, error) {
					key := spineEvidenceKey([]byte(selected.FamilyKey))
					raw, e := s.preparedURLValue(v, key)
					if e != nil {
						return nil, e
					}
					if len(raw) == 0 {
						return nil, nil
					}
					if fmt.Sprintf("%x", sha256.Sum256(raw)) != selected.ExpectedDigest {
						return nil, codec.ErrReadChanged
					}
					c, e := message.DecodeAnalysisCompletion(raw)
					if e != nil {
						return nil, e
					}
					rows := []codec.Mutation{{Record: codec.Record{Key: []byte(selected.FamilyKey)}, Delete: true}}
					if c.ExpiresAt > 0 {
						rows = append(rows, codec.Mutation{Record: codec.Record{Key: completionExpiryKey(c)}, Delete: true})
					}
					return rows, nil
				})
				if errors.Is(err, codec.ErrReadChanged) {
					continue
				}
				if err != nil {
					return err
				}
				after = pass.next
				continue
			}
			var job []byte
			if strings.HasPrefix(selected.FamilyKey, "trap/family/") && selected.ExpectedDigest != "" {
				err = s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
					writeMatch := s.compactCleanupWriteMatcher(match)
					target, e := codec.PrepareCompactTrapProtection(ctx, spineEvidenceReader{store: s, view: view}, selected.FamilyKey, selected.ExpectedDigest, writeMatch)
					if e != nil {
						return nil, e
					}
					job = bytes.Clone(target.JobKey)
					return target.Mutations, nil
				})
			} else {
				job, err = s.beginCompactFamilyRemoval(ctx, selected.FamilyKey, selected.ExpectedDigest, selected.Signature)
			}
			if errors.Is(err, codec.ErrReadChanged) {
				continue
			}
			if err != nil {
				return err
			}
			if len(job) == 0 {
				return errors.New("matching family produced no durable cleanup target")
			}
			if err := s.finishCompactFamilyCleanup(ctx, job); err != nil {
				return err
			}
			// The selected record may have been deleted, while a sanitized head
			// sorts before it. Final verification below starts from zero.
		}
		after = pass.next
		if pass.done {
			break
		}
	}
	if remove {
		if err := s.cleanTrapResident(ctx, match, true); err != nil {
			return err
		}
		return s.CleanupCompactEvidence(ctx, match, false)
	}
	return fence()
}
