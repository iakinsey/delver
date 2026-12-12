package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

// evidenceTransaction prepares the shared detector against an owner-scoped
// engine. It cannot acknowledge a delivery or flush its owner. The owner must
// include Seal's mutations, routing and projection effects in its replayable
// operation before acknowledging. No worker contract changes.
type evidenceTransaction struct {
	retired       map[string]retiredFamilyReferences
	frames        bool
	typedFamilies map[string]repetition.FamilyState
	ctx           context.Context
	buffer        *bufferedEngine
	operation     string
	trapOperation string // stable delivery identity inside a coalesced owner commit
	families      map[string]json.RawMessage
	allocate      func(string, string) (int64, error)
	routing       func() error
	project       func(repetition.Update) error
}

var _ frontier.EvidenceTransaction = (*evidenceTransaction)(nil)

func newEvidenceTransaction(ctx context.Context, e Engine, operation string) *evidenceTransaction {
	return &evidenceTransaction{ctx: ctx, buffer: newBufferedEngine(e), operation: operation, families: map[string]json.RawMessage{}, typedFamilies: map[string]repetition.FamilyState{}}
}
func evidenceFamily(key string) bool {
	return strings.HasPrefix(key, "trap/family/") || strings.HasPrefix(key, "repeated/family/")
}
func evidenceError(err error) error {
	if errors.Is(err, ErrNotFound) {
		return frontier.ErrEvidenceMissing
	}
	return err
}
func (t *evidenceTransaction) Read(key string, out interface{}) error {
	if err := t.register(key); err != nil {
		return err
	}
	if target, ok := out.(*repetition.FamilyState); ok && t.frames && strings.HasPrefix(key, "repeated/family/") {
		f, err := t.readRepeatedFrame(key)
		if err != nil {
			return err
		}
		*target = cloneRepeatedFamily(f)
		return nil
	}
	var raw []byte
	var err error
	if pending, ok := t.families[key]; ok {
		if pending == nil {
			return frontier.ErrEvidenceMissing
		}
		raw = pending
	} else if evidenceFamily(key) {
		raw, _, err = (FamilyParts{t.buffer}).Load(t.ctx, key)
	} else {
		raw, err = t.buffer.Get(t.ctx, []byte(key))
	}
	if err != nil {
		return evidenceError(err)
	}
	return json.Unmarshal(raw, out)
}
func (t *evidenceTransaction) Write(key string, value interface{}) error {
	if err := t.register(key); err != nil {
		return err
	}
	if f, ok := value.(repetition.FamilyState); ok && t.frames && strings.HasPrefix(key, "repeated/family/") {
		t.typedFamilies[key] = cloneRepeatedFamily(f)
		delete(t.families, key)
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if evidenceFamily(key) {
		t.families[key] = raw
		return nil
	}
	// A replacement site window invalidates its derived hot view. The shared
	// analyzer stages the new projection afterwards in the same owner commit.
	if strings.HasPrefix(key, "repeated/site/") {
		if err := t.invalidateHostRouting(key); err != nil {
			return err
		}
	}
	return t.buffer.Commit(t.ctx, []Mutation{{Record: Record{[]byte(key), raw}}})
}
func (t *evidenceTransaction) invalidateHostRouting(key string) error {
	derived := "native/repeated-host-routing/" + strings.TrimPrefix(key, "repeated/site/")
	if err := t.register(derived); err != nil {
		return err
	}
	return t.buffer.Commit(t.ctx, []Mutation{{Record: Record{Key: []byte(derived)}, Delete: true}})
}
func (t *evidenceTransaction) Delete(key []byte) error {
	if err := t.register(string(key)); err != nil {
		return err
	}
	if evidenceFamily(string(key)) {
		var raw json.RawMessage
		if err := t.Read(string(key), &raw); err != nil && err != frontier.ErrEvidenceMissing {
			return err
		}
		refs := []string{}
		if len(raw) > 0 {
			var err error
			refs, err = evidenceRecordReferences(frontier.ReplayDetectorRecord{Key: string(key), Value: raw})
			if err != nil {
				return err
			}
		}
		if t.retired == nil {
			t.retired = map[string]retiredFamilyReferences{}
		}
		retired := retiredFamilyReferences{References: refs}
		if strings.HasPrefix(string(key), "trap/family/") && len(raw) > 0 {
			var f trap.Family
			if err := json.Unmarshal(raw, &f); err != nil {
				return err
			}
			retired.Signature = f.Signature
		}
		t.retired[string(key)] = retired
		delete(t.typedFamilies, string(key))
		t.families[string(key)] = nil
		return nil
	}
	if strings.HasPrefix(string(key), "repeated/site/") {
		if err := t.invalidateHostRouting(string(key)); err != nil {
			return err
		}
	}
	return t.buffer.Commit(t.ctx, []Mutation{{Record: Record{Key: key}, Delete: true}})
}
func (t *evidenceTransaction) Exists(key []byte) error {
	if err := t.register(string(key)); err != nil {
		return err
	}
	if evidenceFamily(string(key)) {
		if raw, ok := t.families[string(key)]; ok {
			if raw == nil {
				return frontier.ErrEvidenceMissing
			}
			return nil
		}
		_, err := (FamilyParts{t.buffer}).header(t.ctx, familyPrefix(string(key)))
		return evidenceError(err)
	}
	_, err := t.buffer.Get(t.ctx, key)
	return evidenceError(err)
}
func (t *evidenceTransaction) familyFields(key string, fields ...string) ([]byte, error) {
	if err := t.register(key); err != nil {
		return nil, err
	}
	if raw, ok := t.families[key]; ok {
		if raw == nil {
			return nil, frontier.ErrEvidenceMissing
		}
		return raw, nil
	}
	raw, _, err := (FamilyParts{t.buffer}).LoadFields(t.ctx, key, fields...)
	return raw, evidenceError(err)
}
func (t *evidenceTransaction) ReadTrapHeader(key string) (string, []uint64, error) {
	raw, err := t.familyFields(key, "id", "signature")
	if err != nil {
		return "", nil, err
	}
	var f struct {
		ID        string   `json:"id"`
		Signature []uint64 `json:"signature"`
	}
	err = json.Unmarshal(raw, &f)
	return f.ID, f.Signature, err
}
func (t *evidenceTransaction) WriteTrapFamily(key string, f trap.Family) error {
	return t.Write(key, f)
}
func (t *evidenceTransaction) ReadRepeatedFamilyStatus(id string) (string, int, bool, error) {
	if t.frames {
		key := "repeated/family/" + id
		if err := t.register(key); err != nil {
			return "", 0, false, err
		}
		if f, pending := t.typedFamilies[key]; pending {
			return f.Epoch, f.SupportSites, f.Exempt, nil
		}
		if _, pending := t.families[key]; !pending {
			f, err := (repeatedFramesStore{t.buffer}).Status(t.ctx, key)
			if err == nil {
				return f.Epoch, f.SupportSites, f.Exempt, nil
			}
			if !errors.Is(err, ErrNotFound) {
				return "", 0, false, err
			}
		}
		f, err := t.readRepeatedFrame(key)
		return f.Epoch, f.SupportSites, f.Exempt, err
	}
	raw, err := t.familyFields("repeated/family/"+id, "epoch", "support_sites", "exempt")
	if err != nil {
		return "", 0, false, err
	}
	var f struct {
		Epoch        string `json:"epoch"`
		SupportSites int    `json:"support_sites"`
		Exempt       bool   `json:"exempt"`
	}
	err = json.Unmarshal(raw, &f)
	return f.Epoch, f.SupportSites, f.Exempt, err
}
func (t *evidenceTransaction) ReadRepeatedCandidate(id string, full bool) (f repetition.FamilyState, complete bool, err error) {
	key := "repeated/family/" + id
	if t.frames {
		if err = t.register(key); err != nil {
			return f, false, err
		}
		if !full {
			if pending, ok := t.typedFamilies[key]; ok {
				return repetition.FamilyState{Family: repetition.Family{ID: pending.ID}, Prototype: cloneRepeatedFamily(pending).Prototype}, false, nil
			}
			if _, pending := t.families[key]; !pending {
				f, err = (repeatedFramesStore{t.buffer}).Candidate(t.ctx, key)
				if err == nil {
					return f, false, nil
				}
				if !errors.Is(err, ErrNotFound) {
					return f, false, err
				}
			}
		}
		f, err = t.readRepeatedFrame(key)
		return f, true, err
	}
	if full {
		err = t.Read(key, &f)
		return f, true, err
	}
	raw, e := t.familyFields(key, "id", "prototype")
	if e != nil {
		return f, false, e
	}
	err = json.Unmarshal(raw, &f)
	return f, false, err
}
func (t *evidenceTransaction) Increment(key string, n int64) error {
	var old int64
	if err := t.Read(key, &old); err != nil && err != frontier.ErrEvidenceMissing {
		return err
	}
	if n > 0 && old > math.MaxInt64-n || n < 0 && old < math.MinInt64-n {
		return errors.New("evidence counter overflow")
	}
	return t.Write(key, old+n)
}
func (t *evidenceTransaction) AllocateSourceID(uri, site string) (int64, error) {
	if t.allocate == nil {
		return 0, errors.New("source ID ownership not configured")
	}
	return t.allocate(uri, site)
}
func (t *evidenceTransaction) StructureCandidates(namespace string, signature []uint64) (map[string]bool, error) {
	out := map[string]bool{}
	if namespace != "trap/band/" && namespace != "repeated/band/" {
		return nil, errors.New("invalid structural namespace")
	}
	if len(signature) != 64 {
		return out, nil
	}
	for _, prefix := range trap.BandPrefixes(namespace, signature) {
		rows, err := t.buffer.Scan(t.ctx, prefix, nil, 64)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[string(row.Key[len(prefix):])] = true
			if len(out) == 64 {
				return out, nil
			}
		}
	}
	return out, nil
}
func (t *evidenceTransaction) IndexStructure(namespace, id string, signature []uint64) error {
	if (namespace != "trap/band/" && namespace != "repeated/band/") || len(signature) != 64 || id == "" {
		return errors.New("invalid structural reference")
	}
	for _, prefix := range trap.BandPrefixes(namespace, signature) {
		if err := t.Write(string(prefix)+id, true); err != nil {
			return err
		}
	}
	return nil
}
func (t *evidenceTransaction) InvalidateStructure(string) {} // no cross-transaction cache
func (t *evidenceTransaction) MarkRouting() error {
	if t.routing == nil {
		return errors.New("routing owner not configured")
	}
	return t.routing()
}
func (t *evidenceTransaction) Project(u repetition.Update) error {
	if t.project == nil {
		return errors.New("projection owner not configured")
	}
	return t.project(u)
}

// Seal composes only the final value of each family. Multiple detector writes
// cannot publish an intermediate receipt with the same operation identity.
// FamilyParts commits remain private in the buffer until the owner commits.
func (t *evidenceTransaction) Seal() error {
	if t.operation == "" {
		return errors.New("evidence operation identity required")
	}
	keys := make([]string, 0, len(t.families))
	for key := range t.families {
		keys = append(keys, key)
	}
	for key := range t.typedFamilies {
		if _, exists := t.families[key]; !exists {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		if prep, ok := t.buffer.Engine.(*evidencePreparation); ok && prep.lab.concurrentEvidence.Load() && prep.minimumSites > 0 && strings.HasPrefix(key, "repeated/family/") {
			status := eligibilityStatus{MinimumSites: prep.minimumSites}
			if f, typed := t.typedFamilies[key]; typed {
				status.Epoch = f.Epoch
				status.Active = f.SupportSites >= prep.minimumSites && !f.Exempt
			} else if raw := t.families[key]; raw != nil {
				var fields struct {
					Epoch        string `json:"epoch"`
					SupportSites int    `json:"support_sites"`
					Exempt       bool   `json:"exempt"`
				}
				if err := json.Unmarshal(raw, &fields); err != nil {
					return err
				}
				status.Epoch = fields.Epoch
				status.Active = fields.SupportSites >= prep.minimumSites && !fields.Exempt
			}
			prep.eligibilityUpdates[strings.TrimPrefix(key, "repeated/family/")] = status
		}
		directory, err := json.Marshal(key)
		if err != nil {
			return err
		}
		if err = t.buffer.Commit(t.ctx, []Mutation{{Record: Record{familyDirectoryKey(key), directory}}}); err != nil {
			return err
		}
		if raw, pending := t.families[key]; pending && raw == nil {
			prefix := familyPrefix(key)
			head, err := (FamilyParts{t.buffer}).header(t.ctx, prefix)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			unique := map[string]bool{}
			for _, field := range head.Fields {
				for _, ref := range field.Parts {
					unique[ref.Hash] = true
				}
			}
			garbage := familyGarbage{}
			for hash := range unique {
				garbage.Parts = append(garbage.Parts, hash)
			}
			sort.Strings(garbage.Parts)
			raw, err := json.Marshal(garbage)
			if err != nil {
				return err
			}
			retiredRaw, err := json.Marshal(t.retired[key])
			if err != nil {
				return err
			}
			if err = t.buffer.Commit(t.ctx, []Mutation{
				{Record: Record{Key: familyRetiredKey(key, t.operation), Value: retiredRaw}},
				{Record: Record{Key: []byte(prefix + "head")}, Delete: true},
				{Record: Record{Key: []byte(prefix + "compact-repeated")}, Delete: true},
				{Record: Record{Key: []byte(prefix + "compact-match")}, Delete: true},
				{Record: Record{Key: []byte(prefix + "compact-status")}, Delete: true},
				{Record: Record{Key: []byte(prefix + "gc/retire-" + familyHash([]byte(t.operation))), Value: raw}},
			}); err != nil {
				return err
			}
			continue
		}
		if f, typed := t.typedFamilies[key]; typed {
			head, err := (FamilyParts{t.buffer}).header(t.ctx, familyPrefix(key))
			if errors.Is(err, ErrNotFound) {
				head = familyHeader{}
			} else if err != nil {
				return err
			}
			if _, err = (repeatedFramesStore{t.buffer}).Apply(t.ctx, key, f, head.Digest, t.operation); err != nil {
				return err
			}
			continue
		}
		_, digest, err := (FamilyParts{t.buffer}).Load(t.ctx, key)
		if errors.Is(err, ErrNotFound) {
			digest = ""
		} else if err != nil {
			return err
		}
		if _, err = (FamilyParts{t.buffer}).Apply(t.ctx, key, t.families[key], digest, t.operation); err != nil {
			return fmt.Errorf("seal evidence: %w", err)
		}
	}
	return nil
}

func (t *evidenceTransaction) register(key string) error {
	if evidenceFamily(key) {
		if p, ok := t.buffer.Engine.(*evidencePreparation); ok {
			return p.registerFamily(key)
		}
	}
	return nil
}

func (t *evidenceTransaction) PrepareTrapUpdate(initial trap.Family, o trap.Observation, settings trap.Settings) (frontier.PreparedTrapUpdate, error) {
	key := "trap/family/" + initial.ID
	if p, ok := t.buffer.Engine.(*evidencePreparation); ok && p.trapCatalog != nil {
		return p.trapCatalog.prepare(t, initial, o, settings)
	}
	if err := t.register(key); err != nil {
		return frontier.PreparedTrapUpdate{}, err
	}
	storage := FamilyParts{t.buffer}
	operation := t.operation
	if t.trapOperation != "" {
		operation = t.trapOperation
	}
	prepared, err := storage.PrepareTrapAdvance(t.ctx, key, o, settings)
	if errors.Is(err, ErrNotFound) {
		if err = settings.Validate(); err != nil {
			return frontier.PreparedTrapUpdate{}, err
		}
		advanced := trap.AdvanceFamily(initial, o, &settings)
		header, parts, e := prepareTrapParts(advanced.Family)
		if e != nil {
			return frontier.PreparedTrapUpdate{}, e
		}
		prepared = PreparedTrapAdvance{Digest: header.Digest, FreshLinks: advanced.FreshLinks, Redundancy: advanced.Redundancy, Novelty: advanced.Novelty, Qualified: advanced.Qualified, Eligible: advanced.Eligible, key: key, header: header, parts: parts}
		err = nil
	}
	if err != nil {
		return frontier.PreparedTrapUpdate{}, err
	}
	return frontier.PreparedTrapUpdate{FreshLinks: prepared.FreshLinks, Redundancy: prepared.Redundancy, Novelty: prepared.Novelty, Qualified: prepared.Qualified, Eligible: prepared.Eligible, Stage: func() error {
		directory, err := json.Marshal(key)
		if err != nil {
			return err
		}
		if err = t.buffer.Commit(t.ctx, []Mutation{{Record: Record{familyDirectoryKey(key), directory}}}); err != nil {
			return err
		}
		_, err = storage.CommitTrapAdvance(t.ctx, key, operation, prepared)
		return err
	}}, nil
}

func (t *evidenceTransaction) StageRepeatedHostRouting(canonical string, routing frontier.HostRouting) error {
	return t.Write("native/repeated-host-routing/"+canonical, routing)
}
func (t *evidenceTransaction) ReadRepeatedHostRouting(canonical, hostname string) (family, epoch string, available bool, err error) {
	preparation, ok := t.buffer.Engine.(*evidencePreparation)
	// Old native writers did not maintain this projection. It is authoritative
	// only after the offline, version-fenced reconciliation is complete.
	if !ok || preparation.manifest.DetectorFormat < 2 {
		return "", "", false, nil
	}
	var routing frontier.HostRouting
	err = t.Read("native/repeated-host-routing/"+canonical, &routing)
	if err == frontier.ErrEvidenceMissing {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if routing.Format != 1 {
		return "", "", false, errors.New("unsupported host routing projection")
	}
	return routing.Hosts[hostname], routing.Epoch, true, nil
}

func (t *evidenceTransaction) readRepeatedFrame(key string) (repetition.FamilyState, error) {
	if err := t.register(key); err != nil {
		return repetition.FamilyState{}, err
	}
	if f, ok := t.typedFamilies[key]; ok {
		return cloneRepeatedFamily(f), nil
	}
	if raw, ok := t.families[key]; ok {
		if raw == nil {
			return repetition.FamilyState{}, frontier.ErrEvidenceMissing
		}
		var f repetition.FamilyState
		err := json.Unmarshal(raw, &f)
		return f, err
	}
	f, _, err := (repeatedFramesStore{t.buffer}).Load(t.ctx, key)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return f, err
	}
	raw, _, err := (FamilyParts{t.buffer}).Load(t.ctx, key)
	if err != nil {
		return f, evidenceError(err)
	}
	err = json.Unmarshal(raw, &f)
	return f, err
}
