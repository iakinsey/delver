package frontiercodec

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

// AdmitBatch preserves input positions and per-record outcomes across partial
// shard commits. Each physical owner commits at most 32 URL mutations at once;
// no acknowledgment may use a result until its synchronous commit succeeds.
func (s *WorkerStore) AdmitBatch(ctx context.Context, requests []message.FetcherRequest) []error {
	results := make([]error, len(requests))
	if len(requests) > 128 {
		for i := range results {
			results[i] = errorsLimit
		}
		return results
	}
	type prepared struct {
		index int
		op    *admissionOperation
	}
	prepareStarted := time.Now()
	var trapHints []bool
	if s.evidence != nil {
		uris := make([]string, len(requests))
		for i, r := range requests {
			uris[i] = r.URI
		}
		var err error
		trapHints, err = s.evidenceTrapExclusions(ctx, uris)
		if err != nil {
			for i := range results {
				results[i] = err
			}
			return results
		}
	}
	owners := s.owners()
	groups := make([][]prepared, len(owners))
	for i, r := range requests {
		var hint []bool
		if trapHints != nil {
			hint = trapHints[i : i+1]
		}
		op, err := s.prepareAdmission(ctx, r, hint...)
		if err != nil || op == nil {
			results[i] = err
			continue
		}
		owner, err := s.lab.routeCapturedSite(site.Key(op.request.URI))
		if err != nil {
			results[i] = err
			continue
		}
		groups[owner.Shard] = append(groups[owner.Shard], prepared{i, op})
	}
	s.measurePhase("native_admission_prepare", prepareStarted)
	var wait sync.WaitGroup
	for shard, group := range groups {
		if len(group) == 0 {
			continue
		}
		wait.Add(1)
		go func(owner Owner, group []prepared) {
			defer wait.Done()
			for start := 0; start < len(group); start += 32 {
				part := group[start:min(start+32, len(group))]
				var pending []prepared
				ownerStarted := time.Now()
				ops := make([]*admissionOperation, len(part))
				for i, p := range part {
					ops[i] = p.op
				}
				err := s.withNativeAdmissionEvidence(ctx, ops, func() error {
					uris := make([]string, len(part))
					for i, prepared := range part {
						uris[i] = prepared.op.request.URI
					}
					return s.withURLMutation(owner, uris, func(e Engine) error {
						s.measurePhase("native_admission_owner_wait", ownerStarted)
						buildStarted := time.Now()
						if err := s.HealthError(); err != nil {
							return err
						}
						buffer := newBufferedEngine(e)
						committed := false
						defer func() {
							if !committed {
								clear(s.lab.shards[owner.Shard].idRanges)
							}
						}()
						var refs []string
						for _, p := range part {
							if err := ctx.Err(); err != nil {
								return err
							}
							if err := s.policy.Check(p.op.request.URI); err != nil {
								results[p.index] = err
								continue
							}
							child := newBufferedEngine(buffer)
							after, err := s.prepareMutation(ctx, p.op.request.URI, owner, child, s.admissionMutation(ctx, p.op))
							if err != nil {
								s.finishAdmission(p.op, false)
								clear(s.lab.shards[owner.Shard].idRanges)
								if errors.Is(err, frontier.ErrCapacity) || errors.Is(err, frontier.ErrRejected) || errors.Is(err, frontier.ErrTrapExcluded) || errors.Is(err, protection.ErrBlocked) || errors.Is(err, errPreparedEvidenceChanged) {
									results[p.index] = err
									continue
								}
								return err
							}
							if err = child.Flush(ctx); err != nil {
								return err
							}
							refs = append(refs, p.op.refs...)
							if after != nil {
								refs = append(refs, after.Candidate.Request.URI, after.Candidate.Request.Origin, after.Candidate.Request.ScopeRoot)
							}
							pending = append(pending, p)
						}
						s.measurePhase("native_admission_build", buildStarted)
						flushStarted := time.Now()
						err := s.flushMutation(ctx, buffer, refs, func() error {
							for _, p := range pending {
								if err := checkAdmissionEvidence(p.op); err != nil {
									return err
								}
							}
							return nil
						})
						s.measurePhase("native_admission_flush", flushStarted)
						if err != nil {
							return err
						}
						committed = true
						return nil
					})
				})
				if err != nil {
					for _, p := range part {
						s.finishAdmission(p.op, false)
						if results[p.index] == nil {
							results[p.index] = s.admissionError(err, p.op.request.URI)
						}
					}
				} else {
					for _, p := range pending {
						s.finishAdmission(p.op, true)
					}
				}
			}
		}(owners[shard], group)
	}
	wait.Wait()
	for i, err := range results {
		if errors.Is(err, errAdmissionReferencesChanged) {
			// Re-prepare the eligible target immediately with current provenance.
			// Waiting for a full staged-cursor rotation can take an entire backlog.
			results[i] = s.Admit(ctx, requests[i])
			continue
		}
		if errors.Is(err, errPreparedEvidenceChanged) {
			s.admissionDeferral()
		}
	}
	return results
}
