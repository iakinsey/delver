package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// Detector keeps policy calculation in frontier.EvidenceAnalyzer while owning
// only its native storage access. It starts no workers and changes no queue or
// message interface. Runtime activation remains separate from this prototype.
type Detector struct {
	trapCatalog       *residentTrapOwners
	lab               *Lab
	analyzer          frontier.EvidenceAnalyzer
	policy            *protection.Policy
	projectionMu      sync.Mutex
	projectionNext    atomic.Uint64
	evidenceGroups    [16]evidenceGroupLane
	groupFallbackOnce sync.Once
}

func NewDetector(l *Lab, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy) (*Detector, error) {
	return newDetector(l, analyzer, policy, false)
}
func NewResidentDetector(l *Lab, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy) (*Detector, error) {
	d, err := newDetector(l, analyzer, policy, true)
	if err != nil {
		return nil, err
	}
	if err := l.enableTrapEvents(); err != nil {
		return nil, err
	}
	d.trapCatalog = &residentTrapOwners{lab: l, cache: map[string]residentTrapCached{}, pool: NewResidentMemory(8 << 20)}
	return d, nil
}
func newDetector(l *Lab, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy, resident bool) (*Detector, error) {
	if l == nil || policy == nil {
		return nil, errors.New("native detector storage and protection required")
	}
	l.manifestMu.Lock()
	compact := l.manifest.TrapEvents
	l.manifestMu.Unlock()
	if compact && !resident {
		return nil, errors.New("compact trap events require resident detector ownership")
	}
	if err := analyzer.Repeated.Validate(); err != nil {
		return nil, err
	}
	return &Detector{lab: l, analyzer: analyzer, policy: policy}, nil
}

func (l *Lab) validateEvidenceReads(ctx context.Context, op checkedOperation) error {
	unlockKeys := l.lockEvidenceKeys(op)
	defer unlockKeys()
	return l.validateEvidenceReadsLocked(ctx, op)
}
func (l *Lab) validateEvidenceReadsLocked(ctx context.Context, op checkedOperation) error {
	owners := map[int]Owner{}
	for _, read := range op.Reads {
		if old, ok := owners[read.Owner.Shard]; ok && old != read.Owner {
			return ErrStaleOwner
		}
		owners[read.Owner.Shard] = read.Owner
	}
	unlock, err := l.lockCheckedOwners(owners, map[int]bool{})
	if err != nil {
		return err
	}
	defer unlock()
	for _, read := range op.Reads {
		if err := l.validatePreparedRead(ctx, l.shards[read.Owner.Shard].engine, read); err != nil {
			return err
		}
	}
	return ctx.Err()
}
func (d *Detector) read(ctx context.Context, visit func(*evidenceTransaction) error) error {
	return d.readWithApply(ctx, visit, nil)
}

// Keep the bounded logical read fences through a URL mutation, without holding
// any physical-shard read lock while the callback acquires its URL writer.
// Detector writers take these same logical fences before physical writers.
func (d *Detector) readWithApply(ctx context.Context, visit func(*evidenceTransaction) error, apply func() error) error {
	if d.lab.concurrentEvidence.Load() {
		d.lab.evidenceMaintenance.RLock()
		defer d.lab.evidenceMaintenance.RUnlock()
	}
	for attempt := 0; attempt < 3; attempt++ {
		if d.lab.closed.Load() || d.lab.fenced.Load() {
			return ErrStaleOwner
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		d.lab.manifestMu.Lock()
		coordinator := d.lab.manifest.Owners[0]
		d.lab.manifestMu.Unlock()
		prep := d.lab.prepareEvidence(coordinator)
		prep.exactReads = true
		tx := newEvidenceTransaction(ctx, prep, "read-only")
		err := visit(tx)
		if err == nil && (len(tx.buffer.writes) != 0 || len(tx.families) != 0) {
			err = errors.New("detector query attempted a write")
		}
		op, closeErr := prep.plan("read-only", nil)
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		unlock := d.lab.lockEvidenceKeys(op)
		readChanged := false
		err = func() error {
			defer unlock()
			if err := d.lab.validateEvidenceReadsLocked(ctx, op); err != nil {
				readChanged = errors.Is(err, ErrReadChanged)
				return err
			}
			if apply != nil {
				return apply()
			}
			return nil
		}()
		if readChanged {
			continue
		}
		return err
	}
	return ErrReadChanged
}
func (d *Detector) EvidenceTrapExclusions(ctx context.Context, uris []string) ([]bool, error) {
	if len(uris) > 128 {
		return nil, errors.New("trap lookup exceeds 128 records")
	}
	result := make([]bool, len(uris))
	err := d.read(ctx, func(tx *evidenceTransaction) error {
		clear(result)
		for i, raw := range uris {
			key := site.Key(raw)
			if key == "" {
				continue
			}
			if err := tx.Exists([]byte("trap/allow/" + key)); err == nil {
				continue
			} else if err != frontier.ErrEvidenceMissing {
				return err
			}
			if err := tx.Exists([]byte("trap/blocked/" + key)); err == nil {
				result[i] = true
			} else if err != frontier.ErrEvidenceMissing {
				return err
			}
		}
		return nil
	})
	return result, err
}
func (d *Detector) EvidenceTrapExcluded(ctx context.Context, raw string) (bool, error) {
	values, err := d.EvidenceTrapExclusions(ctx, []string{raw})
	if err != nil {
		return false, err
	}
	return values[0], nil
}
func (d *Detector) EvidenceSource(ctx context.Context, uri string) (id int64, repeated bool, err error) {
	if d.analyzer.Repeated.Mode == "off" {
		return 0, false, ctx.Err()
	}
	err = d.read(ctx, func(tx *evidenceTransaction) error {
		id, repeated = 0, false
		lookup := d.analyzer.NewClassifier(tx)
		var err error
		id, err = lookup.Reference(uri)
		if err != nil || id == 0 {
			return err
		}
		if d.analyzer.Repeated.Mode == "deprioritize" {
			repeated, err = lookup.Source(id)
		}
		return err
	})
	return
}
func (d *Detector) ClassifyEvidenceCandidates(ctx context.Context, inputs []frontier.EvidenceInput) ([]frontier.Candidate, error) {
	return d.classifyEvidenceCandidates(ctx, inputs, nil)
}

// WithEvidenceCandidates is an optional native-resource internal capability;
// it changes no worker or queue interface. The callback must still validate URL
// generations and protection at its authoritative durable write boundary.
func (d *Detector) WithEvidenceCandidates(ctx context.Context, inputs []frontier.EvidenceInput, apply func([]frontier.Candidate) error) error {
	if apply == nil {
		return errors.New("classification commit callback required")
	}
	_, err := d.classifyEvidenceCandidates(ctx, inputs, apply)
	return err
}
func (d *Detector) classifyEvidenceCandidates(ctx context.Context, inputs []frontier.EvidenceInput, apply func([]frontier.Candidate) error) ([]frontier.Candidate, error) {
	if len(inputs) > 128 {
		return nil, fmt.Errorf("classification exceeds 128 records")
	}

	result := make([]frontier.Candidate, len(inputs))
	pending := []int{}
	for i, input := range inputs {
		c := input.Candidate
		if d.analyzer.Repeated.Mode == "off" {
			if c.Terminal == 0 {
				c.Repeated = false
			}
			result[i] = c
			continue
		}
		if c.NormalPinned || input.Incoming == "" {
			c.NormalPinned = true
			if c.Terminal == 0 {
				c.Repeated = false
			}
			result[i] = c
			continue
		}
		if c.Terminal != 0 && input.Incoming == c.Request.Origin {
			result[i] = c
			continue
		}
		pending = append(pending, i)
	}
	if len(pending) == 0 {
		if apply != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return result, apply(result)
		}
		return result, ctx.Err()
	}
	var commit func() error
	if apply != nil {
		commit = func() error { return apply(result) }
	}
	err := d.readWithApply(ctx, func(tx *evidenceTransaction) error {
		lookup := d.analyzer.NewClassifier(tx)
		for _, i := range pending {
			input := inputs[i]
			c := input.Candidate
			lookup = lookup.ForCandidate(len(c.Origins))
			if c.Origins != nil {
				c.Origins = append(make([]int64, 0, len(c.Origins)), c.Origins...)
			}
			if err := lookup.MergeOrigins(&c, input.Incoming); err != nil {
				return err
			}
			if c.Terminal == 0 {
				var err error
				c.Repeated, err = lookup.IsRepeated(c)
				if err != nil {
					return err
				}
			}
			result[i] = c
		}
		return nil
	}, commit)
	return result, err
}

func (d *Detector) ClassifyEvidenceCandidate(ctx context.Context, c frontier.Candidate, incoming string) (frontier.Candidate, error) {
	result, err := d.ClassifyEvidenceCandidates(ctx, []frontier.EvidenceInput{{Candidate: c, Incoming: incoming}})
	if err != nil {
		return c, err
	}
	return result[0], nil
}
