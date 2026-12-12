package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// Sequence ranges preserve global FIFO ordering without a synchronous global
// write per URL. They are separate from stable bucket-owned URL identities.
// Call only before taking a destination's mutation lock.
func (s *WorkerStore) nextSequence(ctx context.Context) (int64, error) {
	s.sequenceMu.Lock()
	defer s.sequenceMu.Unlock()
	if s.sequenceNext == s.sequenceEnd {
		s.lab.manifestMu.Lock()
		owner := s.lab.manifest.route("native-sequence")
		s.lab.manifestMu.Unlock()
		var start uint64
		err := s.lab.WithURLMutation(owner, func(e Engine) error {
			upper := s.sequenceSeed
			if raw, err := e.Get(ctx, []byte("native/sequence-upper")); err == nil {
				if err = json.Unmarshal(raw, &upper); err != nil {
					return err
				}
				if upper < s.sequenceSeed {
					upper = s.sequenceSeed
				}
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			if upper > math.MaxInt64-65536 {
				return errors.New("frontier sequence space exhausted")
			}
			start = upper + 1
			raw, err := json.Marshal(upper + 65536)
			if err != nil {
				return err
			}
			return e.Commit(ctx, []Mutation{{Record: Record{[]byte("native/sequence-upper"), raw}}})
		})
		if err != nil {
			return 0, err
		}
		s.sequenceNext, s.sequenceEnd = start, start+65536
	}
	value := s.sequenceNext
	s.sequenceNext++
	return int64(value), nil
}

func (s *WorkerStore) exclusionPolicy() string {
	list := append([]string(nil), s.params.ExcludedExtensions...)
	sort.Strings(list)
	return fmtDigest(sha256.Sum256([]byte(strings.Join(list, ","))))
}
func fmtDigest(h [32]byte) string {
	const digits = "0123456789abcdef"
	var out [64]byte
	for i, b := range h {
		out[i*2] = digits[b>>4]
		out[i*2+1] = digits[b&15]
	}
	return string(out[:])
}

type admissionOperation struct {
	request                      message.FetcherRequest
	refs                         []string
	sequence                     int64
	ticket, newRecord, committed bool
	evidenceInput                frontier.Candidate
	evidenceRecordID             int64
	evidenceExists               bool
	preparedEvidence             *frontier.PreparedEvidence
	nativeEvidence               *frontier.Candidate
}

func (s *WorkerStore) prepareAdmission(ctx context.Context, r message.FetcherRequest, trapHint ...bool) (*admissionOperation, error) {
	if r.Depth < 0 || r.Hops < 0 {
		return nil, errors.New("negative traversal depth")
	}
	uri, err := frontiermodel.Normalize(r.URI, "")
	if err != nil {
		return nil, err
	}
	r.URI = uri
	if err = s.policy.Check(uri); err != nil {
		return nil, err
	}
	if util.URLFileExcluded(uri, s.params.ExcludedExtensions) {
		return nil, nil
	}
	if s.evidence != nil {
		var blocked bool
		if len(trapHint) > 0 {
			blocked = trapHint[0]
		} else {
			blocked, err = s.evidenceTrapExcluded(ctx, uri)
			if err != nil {
				return nil, err
			}
		}
		if blocked {
			return nil, frontier.ErrTrapExcluded
		}
	}
	refs := []string{uri}
	for _, ref := range []*string{&r.Origin, &r.ScopeRoot} {
		if *ref == "" {
			continue
		}
		if err = s.policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
			*ref = ""
		} else if err != nil {
			return nil, err
		} else {
			refs = append(refs, *ref)
		}
	}
	_, record, exists, err := s.lookup(ctx, uri)
	if err != nil {
		return nil, err
	}
	// A previously unseen URL cannot change retained provenance or a better
	// path. When the frontier is full, leave its staged position pending before
	// allocating a sequence or preparing family evidence. This is only a hint:
	// every actual insertion still takes the authoritative capacity ticket.
	if !exists && s.active.Load() >= int64(s.params.MaxPending) {
		return nil, frontier.ErrCapacity
	}
	var sequence int64
	if !exists {
		sequence, err = s.nextSequence(ctx)
		if err != nil {
			return nil, err
		}
	}
	input := frontier.Candidate{Request: r, State: "pending", Sequence: sequence}
	if exists {
		input, err = s.protectedCandidateSources(record.Candidate)
		if err != nil {
			return nil, err
		}
	}
	return &admissionOperation{request: r, refs: refs, sequence: sequence, evidenceInput: input, evidenceRecordID: record.ID, evidenceExists: exists}, nil
}

func (s *WorkerStore) admissionMutation(ctx context.Context, op *admissionOperation) workerMutation {
	r := op.request
	uri := r.URI
	return func(owner Owner, b *bufferedEngine, before *CandidateRecord, id int64) (*CandidateRecord, error) {
		var c frontier.Candidate
		if before != nil {
			c = before.Candidate
		} else {
			c = frontier.Candidate{Request: r, State: "pending", Sequence: op.sequence, Discovered: s.now().UnixNano()}
		}
		if s.detector != nil {
			if op.nativeEvidence == nil || (before != nil) != op.evidenceExists || before != nil && (before.ID != op.evidenceRecordID || !reflect.DeepEqual(before.Candidate, op.evidenceInput)) {
				return nil, errPreparedEvidenceChanged
			}
			c.NormalPinned, c.Repeated, c.Origins = op.nativeEvidence.NormalPinned, op.nativeEvidence.Repeated, op.nativeEvidence.Origins
		} else if s.evidence != nil {
			if op.preparedEvidence == nil {
				var err error
				c, err = s.evidence.ClassifyEvidenceCandidate(ctx, c, r.Origin)
				if err != nil {
					return nil, err
				}
			} else {
				if (before != nil) != op.evidenceExists || before != nil && (before.ID != op.evidenceRecordID || !reflect.DeepEqual(before.Candidate, op.evidenceInput)) || !op.preparedEvidence.Revision.Current() {
					return nil, errPreparedEvidenceChanged
				}
				prepared := op.preparedEvidence.Candidate
				c.NormalPinned, c.Repeated, c.Origins = prepared.NormalPinned, prepared.Repeated, prepared.Origins
			}
		}
		if before != nil && frontiermodel.CoalescibleDiscovery(c, r, s.exclusionPolicy()) {
			return &CandidateRecord{ID: id, Candidate: c, TrapExcluded: before.TrapExcluded}, nil
		}
		if before != nil && c.State == "retry_wait" {
			c.Request.Depth, c.Request.Hops, c.Request.ScopeRoot, c.Request.Origin = r.Depth, r.Hops, r.ScopeRoot, r.Origin
			return &CandidateRecord{ID: id, Candidate: c}, nil
		}
		needsSlot := before == nil || c.Terminal != 0
		if needsSlot {
			n, err := readSiteCount(ctx, b, site.Key(uri))
			if err != nil {
				return nil, err
			}
			if n >= int64(s.params.MaxPendingPerOrigin) {
				return nil, frontier.ErrCapacity
			}
			if !s.ticket() {
				return nil, frontier.ErrCapacity
			}
			op.ticket = true
		}
		if before != nil && c.State == "reserved" {
			if err := b.Commit(ctx, []Mutation{{Record: Record{Key: reservedKey(c, id)}, Delete: true}}); err != nil {
				return nil, err
			}
		}
		if before != nil && c.State == "excluded" {
			host := c.Request.Host
			c.Request = r
			c.Request.Host = host
			c.Request.Protocol = types.ProtocolHTTP
			c.Request.RequestID = s.newID()
			c.Request.FrontierGeneration = c.Request.RequestID
			c.Request.Attempt = 0
			c.ExclusionPolicy = ""
			c.LastFailure = ""
			c.NextAttempt = 0
			c.Discovered = s.now().UnixNano()
		}
		if before == nil {
			if op.sequence == 0 {
				return nil, errors.New("concurrent identity requires sequence preparation")
			}
			u, err := url.Parse(uri)
			if err != nil {
				return nil, err
			}
			if c.Request.RequestID == "" {
				c.Request.RequestID = s.newID()
			}
			c.Request.FrontierGeneration = c.Request.RequestID
			c.Request.Host = u.Host
			c.Request.Protocol = types.ProtocolHTTP
			if id == 0 {
				s.lab.manifestMu.Lock()
				m := s.lab.manifest
				s.lab.manifestMu.Unlock()
				rows, err := s.lab.internPart(ctx, m, owner, b, []IdentityRef{{URI: uri, Origin: u.Scheme + "://" + u.Host, Site: site.Key(uri)}})
				if err != nil {
					return nil, err
				}
				id = rows[0].ID
			}
			if err := incrementNative(ctx, b, "native/admitted"); err != nil {
				return nil, err
			}
			op.newRecord = true
		}
		c.Request.Depth, c.Request.Hops = r.Depth, r.Hops
		c.Terminal = 0
		c.State = "pending"
		return &CandidateRecord{ID: id, Candidate: c}, nil
	}
}

func (s *WorkerStore) finishAdmission(op *admissionOperation, committed bool) {
	if op == nil || op.committed {
		return
	}
	if !committed {
		if op.ticket {
			s.active.Add(-1)
			op.ticket = false
		}
		return
	}
	op.committed = true
	if op.newRecord {
		s.retained.Add(1)
	}
}

// A late block on provenance is not a block on its eligible destination. Keep
// the staged position and retry with sanitized references instead of returning
// the target-block disposition that discovery draining durably discards.
var errAdmissionReferencesChanged = errors.New("admission provenance changed under protection")

func (s *WorkerStore) admissionError(err error, uri string) error {
	if errors.Is(err, protection.ErrBlocked) {
		if current := s.policy.Check(uri); current != nil {
			return current
		}
		return errAdmissionReferencesChanged
	}
	return err
}

func (s *WorkerStore) Admit(ctx context.Context, r message.FetcherRequest) error {
	var sequence int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		op, err := s.prepareAdmission(ctx, r)
		if err != nil || op == nil {
			return err
		}
		if !op.evidenceExists {
			if sequence == 0 {
				sequence = op.sequence
			} else {
				op.sequence = sequence
				op.evidenceInput.Sequence = sequence
			}
		}
		err = s.withNativeAdmissionEvidence(ctx, []*admissionOperation{op}, func() error {
			return s.policy.GuardMany(op.refs, func() error {
				_, err := s.mutate(ctx, op.request.URI, s.admissionMutation(ctx, op), func() error { return checkAdmissionEvidence(op) })
				return err
			})
		})
		err = s.admissionError(err, op.request.URI)
		if err != nil {
			s.finishAdmission(op, false)
			if errors.Is(err, errPreparedEvidenceChanged) || errors.Is(err, errAdmissionReferencesChanged) {
				s.admissionDeferral()
				continue
			}
			return err
		}
		s.finishAdmission(op, true)
		return nil
	}
}
