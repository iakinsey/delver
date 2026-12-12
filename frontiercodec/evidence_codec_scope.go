package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"sort"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// EvidenceCallbacks join detector effects to the caller's existing ownership,
// allocation and projection protocol. They do not commit or acknowledge input.
type EvidenceCallbacks struct {
	AllocateSourceID func(uri, site string) (int64, error)
	MarkRouting      func() error
	Project          func(repetition.Update) error
}

// CompactAnalysis is preparation, never a durable acknowledgment. Its owner
// must hold the protection guards through its synchronous commit and include
// these mutations, projection and routing effects in that same operation.
// Revalidate rejects a preparation whose protection snapshot changed.
type CompactAnalysis struct {
	Mutations      []Mutation
	References     []string
	Receipt        string
	GatewayBlocked bool // Historical delivery result; exclusions below honor current overrides.
	ExcludedSites  []string
	Changed        bool
	Revalidate     func() error
}

// CompactAnalysisInput contains bounded derived detector input, not the source
// analysis or its page text. Prepare it before entering a native owner turn so
// fingerprint construction cannot occupy that owner's publication path.
type CompactAnalysisInput struct {
	input    *preparedNativeEvidence
	analyzer frontier.EvidenceAnalyzer
	fence    func() error
}

func PrepareCompactAnalysisInput(ctx context.Context, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy, id string, analysis message.CompositeAnalysis, links features.URIs, recordRepeated bool) (CompactAnalysisInput, error) {
	if err := ctx.Err(); err != nil {
		return CompactAnalysisInput{}, err
	}
	if err := analyzer.Repeated.Validate(); err != nil {
		return CompactAnalysisInput{}, err
	}
	if analyzer.Traps != nil {
		if err := analyzer.Traps.Validate(); err != nil {
			return CompactAnalysisInput{}, err
		}
	}
	fence := policy.WriteFence()
	if analyzer.Traps != nil {
		settings := *analyzer.Traps
		analyzer.Traps = &settings
	}
	input, err := prepareEvidenceInput(ctx, analyzer, policy, id, analysis, links, recordRepeated)
	if err == nil {
		err = fence()
	}
	if err != nil {
		return CompactAnalysisInput{}, err
	}
	return CompactAnalysisInput{input: &input, analyzer: analyzer, fence: fence}, nil
}

func (p CompactAnalysisInput) References() []string {
	if p.input == nil {
		return nil
	}
	return append([]string(nil), p.input.refs...)
}

func (p CompactAnalysisInput) Prepare(ctx context.Context, reader Reader, callbacks EvidenceCallbacks) (CompactAnalysis, error) {
	if p.input == nil || p.fence == nil || reader == nil {
		return CompactAnalysis{}, errors.New("prepared compact analysis input required")
	}
	if err := p.fence(); err != nil {
		return CompactAnalysis{}, err
	}
	input := *p.input
	out := CompactAnalysis{References: p.References(), Receipt: input.key, Revalidate: p.fence}
	references := newEvidenceReferences(out.References)
	var err error
	out.Mutations, err = PrepareCompactEvidence(ctx, referencedEvidenceReader{Reader: reader, references: references}, input.key, callbacks, func(value frontier.EvidenceTransaction) error {
		tx, ok := value.(*evidenceTransaction)
		if !ok {
			return errors.New("compact evidence transaction required")
		}
		var err error
		out.GatewayBlocked, out.Changed, err = applyEvidenceObservation(p.analyzer, tx, input, nil)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, raw := range []string{input.uri, input.effective} {
			canonical := site.Key(raw)
			if canonical == "" || seen[canonical] {
				continue
			}
			seen[canonical] = true
			if err := tx.Exists([]byte("trap/allow/" + canonical)); err == nil {
				continue
			} else if err != frontier.ErrEvidenceMissing {
				return err
			}
			if err := tx.Exists([]byte("trap/blocked/" + canonical)); err == nil {
				out.ExcludedSites = append(out.ExcludedSites, canonical)
			} else if err != frontier.ErrEvidenceMissing {
				return err
			}
		}
		return nil
	})
	if err == nil {
		for _, row := range out.Mutations {
			if err = references.visit(row); err != nil {
				break
			}
		}
		out.References = references.sorted()
	}
	if err == nil {
		err = p.fence()
	}
	if err != nil {
		return CompactAnalysis{}, err
	}
	return out, nil
}

// PrepareCompactAnalysis accepts the ordinary worker analysis, including saved
// analysis evidence with plaintext/ngrams removed. It reuses the existing
// repeated-page, redirect/gateway, trap and delivery-replay rules without a Lab.
// This does not activate a resource or provide its migration/purge machinery.
func PrepareCompactAnalysis(ctx context.Context, reader Reader, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy, id string, analysis message.CompositeAnalysis, links features.URIs, recordRepeated bool, callbacks EvidenceCallbacks) (CompactAnalysis, error) {
	input, err := PrepareCompactAnalysisInput(ctx, analyzer, policy, id, analysis, links, recordRepeated)
	if err != nil {
		return CompactAnalysis{}, err
	}
	return input.Prepare(ctx, reader, callbacks)
}

type evidenceCodecReader struct{ Reader }

func (e evidenceCodecReader) Commit(context.Context, []Mutation) error {
	return errors.New("evidence preparation cannot commit its reader")
}
func (e evidenceCodecReader) Close() error {
	return errors.New("evidence preparation cannot close its reader")
}

// PrepareCompactEvidence reuses only the shared analyzer's transaction and
// compact family codecs. It opens no Lab, engine, owner, worker or journal.
// The reader must be one pinned owner version. The apply callback is scoped to
// this call; it must not retain the transaction. Returned mutations are private
// copies for the caller's one synchronous owner commit, including its receipt.
// An error returns no mutations and never flushes an intermediate family write.
func PrepareCompactEvidence(ctx context.Context, reader Reader, operation string, callbacks EvidenceCallbacks, apply func(frontier.EvidenceTransaction) error) ([]Mutation, error) {
	if reader == nil || operation == "" || apply == nil {
		return nil, errors.New("pinned evidence reader, operation and callback required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := newEvidenceTransaction(ctx, evidenceCodecReader{reader}, operation)
	tx.frames = true
	tx.allocate, tx.routing, tx.project = callbacks.AllocateSourceID, callbacks.MarkRouting, callbacks.Project
	defer func() { tx.buffer.flushed = true }()
	if err := apply(tx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.Seal(); err != nil {
		return nil, err
	}
	if err := tx.buffer.failure; err != nil {
		return nil, err
	}
	mutations := make([]Mutation, 0, len(tx.buffer.writes))
	for _, row := range tx.buffer.writes {
		mutations = append(mutations, Mutation{Record: Record{Key: bytes.Clone(row.Key), Value: bytes.Clone(row.Value)}, Delete: row.Delete})
	}
	sort.Slice(mutations, func(i, j int) bool { return bytes.Compare(mutations[i].Key, mutations[j].Key) < 0 })
	return mutations, nil
}
