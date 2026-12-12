package frontiercodec

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/frontier"
)

var errPreparedEvidenceChanged = errors.New("prepared admission evidence changed")

func (s *WorkerStore) prepareAdmissionEvidence(ctx context.Context, ops []*admissionOperation) error {
	if s.evidence == nil || len(ops) == 0 {
		return nil
	}
	inputs := make([]frontier.EvidenceInput, len(ops))
	for i, op := range ops {
		inputs[i] = frontier.EvidenceInput{Candidate: op.evidenceInput, Incoming: op.request.Origin}
	}
	prepared, err := s.evidence.PrepareEvidenceBatch(ctx, inputs)
	if err != nil {
		return err
	}
	for i, op := range ops {
		op.preparedEvidence = &prepared[i]
	}
	return nil
}
func (s *WorkerStore) admissionDeferral() {
	if c := s.observer.Load(); c != nil {
		c.Counter("publication_evidence_prepare_stale", 1)
	}
}

func checkAdmissionEvidence(op *admissionOperation) error {
	if op.preparedEvidence != nil && !op.preparedEvidence.Revision.Current() {
		return errPreparedEvidenceChanged
	}
	return nil
}

func (s *WorkerStore) withNativeAdmissionEvidence(ctx context.Context, ops []*admissionOperation, commit func() error) error {
	if s.detector == nil {
		return commit()
	}
	inputs := make([]frontier.EvidenceInput, len(ops))
	for i, op := range ops {
		inputs[i] = frontier.EvidenceInput{Candidate: op.evidenceInput, Incoming: op.request.Origin}
	}
	return s.detector.WithEvidenceCandidates(ctx, inputs, func(classified []frontier.Candidate) error {
		for i, op := range ops {
			op.nativeEvidence = &classified[i]
		}
		defer func() {
			for _, op := range ops {
				op.nativeEvidence = nil
			}
		}()
		return commit()
	})
}
