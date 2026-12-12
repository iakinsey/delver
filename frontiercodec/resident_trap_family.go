package frontiercodec

// ResidentTrapFamily owns mutable bounded detector state. Normal observations
// append typed events; they do not read/decode/rewrite the full family. The
// existing trap.AdvanceFamily reducer remains the sole policy implementation.
// This is an isolated primitive, not an application protection capability.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

type residentTrapCheckpoint struct {
	Version  int
	Sequence uint64
	Family   trap.Family
}
type residentTrapEvent struct {
	Version     int
	Sequence    uint64
	Observation trap.Observation
}
type ResidentTrapFamily struct {
	mu                   sync.Mutex
	engine               Engine
	policy               *protection.Policy
	settings             trap.Settings
	key                  string
	family               trap.Family
	sequence, checkpoint uint64
	failure              error
}

func residentTrapKey(key, kind string) []byte {
	return []byte("resident/trap/" + familyHash([]byte(key)) + "/" + kind)
}
func OpenResidentTrapFamily(ctx context.Context, e Engine, p *protection.Policy, key string, initial trap.Family, settings trap.Settings) (*ResidentTrapFamily, error) {
	if e == nil || p == nil || key == "" || initial.ID == "" {
		return nil, errors.New("family owner, protection and typed baseline required")
	}
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(initial)
	if err != nil {
		return nil, err
	}
	var family trap.Family
	if err = json.Unmarshal(raw, &family); err != nil {
		return nil, err
	} // exclusive mutable ownership
	binding, err := json.Marshal(struct {
		Version  int
		Key      string
		State    [32]byte
		Settings trap.Settings
	}{1, key, sha256.Sum256(raw), settings})
	if err != nil {
		return nil, err
	}
	marker := residentTrapKey(key, "source")
	old, err := e.Get(ctx, marker)
	if errors.Is(err, ErrNotFound) {
		checkpoint, _ := json.Marshal(residentTrapCheckpoint{1, 0, family})
		if err = p.GuardMany(trapFamilyReferences(family), func() error {
			return e.Commit(ctx, []Mutation{{Record: Record{marker, binding}}, {Record: Record{residentTrapKey(key, "checkpoint"), checkpoint}}})
		}); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if !bytes.Equal(binding, old) {
		return nil, errors.New("resident family baseline/settings changed")
	}
	raw, err = e.Get(ctx, residentTrapKey(key, "checkpoint"))
	if err != nil {
		return nil, err
	}
	var checkpoint residentTrapCheckpoint
	if err = json.Unmarshal(raw, &checkpoint); err != nil {
		return nil, err
	}
	if checkpoint.Version != 1 || checkpoint.Family.ID != initial.ID {
		return nil, errors.New("unsupported resident family checkpoint")
	}
	if err = p.GuardMany(trapFamilyReferences(checkpoint.Family), func() error { return nil }); err != nil {
		return nil, err
	}
	s := &ResidentTrapFamily{engine: e, policy: p, settings: settings, key: key, family: checkpoint.Family, sequence: checkpoint.Sequence, checkpoint: checkpoint.Sequence}
	prefix := residentTrapKey(key, "event/")
	after := append(bytes.Clone(prefix), number(s.sequence)...)
	for {
		rows, err := e.Scan(ctx, prefix, after, 128)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			var event residentTrapEvent
			if err = json.Unmarshal(row.Value, &event); err != nil {
				return nil, err
			}
			if event.Version != 1 || event.Sequence != s.sequence+1 {
				return nil, errors.New("resident family journal gap/version mismatch")
			}
			if err = p.GuardMany(trapObservationReferences(event.Observation), func() error {
				advance := trap.AdvanceFamily(s.family, event.Observation, &s.settings)
				s.family = advance.Family
				return nil
			}); err != nil {
				return nil, err
			}
			s.sequence = event.Sequence
			after = bytes.Clone(row.Key)
		}
		if len(rows) < 128 {
			break
		}
	}
	return s, nil
}
func trapFamilyReferences(f trap.Family) []string {
	refs := []string{}
	for _, sample := range f.Observations {
		refs = append(refs, sample.URI, site.HTTPURL(sample.Site))
	}
	for key := range f.SitePatterns {
		refs = append(refs, site.HTTPURL(key))
	}
	for _, destination := range f.Destinations {
		refs = append(refs, site.HTTPURL(destination))
	}
	return refs
}
func trapObservationReferences(o trap.Observation) []string {
	refs := []string{o.URI, site.HTTPURL(o.Site)}
	for _, destination := range o.Destinations {
		refs = append(refs, site.HTTPURL(destination))
	}
	return refs
}

// Observe acknowledges only after the event, identity receipt and optional
// checkpoint have committed. An ambiguous write fences this owner instead of
// attempting to undo mutations to its exclusively owned evidence.
func (s *ResidentTrapFamily) Observe(ctx context.Context, id string, o trap.Observation) (uint64, error) {
	if err := validateResidentOwner(s.engine); err != nil {
		return 0, err
	}
	if id == "" || o.URI == "" || o.Site == "" || len(o.Signature) != 64 {
		return 0, errors.New("typed observation and delivery identity required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return 0, s.failure
	}
	payload, err := json.Marshal(o)
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256(payload)
	receipt := residentTrapKey(s.key, "receipt/"+familyHash([]byte(id)))
	var committed uint64
	refs := trapObservationReferences(o)
	if s.sequence-s.checkpoint+1 >= uint64(s.settings.FamilyWindow) {
		refs = append(refs, trapFamilyReferences(s.family)...)
	}
	err = s.policy.GuardMany(refs, func() error {
		prior, err := s.engine.Get(ctx, receipt)
		if err == nil {
			if len(prior) != 40 || !bytes.Equal(prior[8:], digest[:]) {
				return errors.New("resident family replay changed observation")
			}
			committed = readResidentSequence(prior[:8])
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if s.sequence == ^uint64(0) {
			return errors.New("resident family sequence exhausted")
		}
		sequence := s.sequence + 1
		// No other reader can observe mutable pre-commit state. On storage failure
		// the owner fences and must recover from its acknowledged event stream.
		advance := trap.AdvanceFamily(s.family, o, &s.settings)
		s.family = advance.Family
		raw, err := json.Marshal(residentTrapEvent{1, sequence, o})
		if err != nil {
			s.failure = err
			return err
		}
		changes := []Mutation{{Record: Record{append(residentTrapKey(s.key, "event/"), number(sequence)...), raw}}, {Record: Record{receipt, append(number(sequence), digest[:]...)}}}
		checkpoint := sequence-s.checkpoint >= uint64(s.settings.FamilyWindow)
		if checkpoint {
			raw, err = json.Marshal(residentTrapCheckpoint{1, sequence, s.family})
			if err != nil {
				s.failure = err
				return err
			}
			changes = append(changes, Mutation{Record: Record{residentTrapKey(s.key, "checkpoint"), raw}})
		}
		if err = s.engine.Commit(ctx, changes); err != nil {
			s.failure = err
			return err
		}
		s.sequence = sequence
		if checkpoint {
			s.checkpoint = sequence
		}
		committed = sequence
		return nil
	})
	return committed, err
}
func readResidentSequence(raw []byte) uint64 {
	var n uint64
	for _, b := range raw {
		n = n<<8 | uint64(b)
	}
	return n
}
func (s *ResidentTrapFamily) Snapshot() (trap.Family, error) {
	if err := validateResidentOwner(s.engine); err != nil {
		return trap.Family{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return trap.Family{}, s.failure
	}
	raw, err := json.Marshal(s.family)
	if err != nil {
		return trap.Family{}, err
	}
	var result trap.Family
	err = json.Unmarshal(raw, &result)
	return result, err
}

// CleanupEvents removes only events already represented by a durable full
// checkpoint. Receipts retain delivery identities. The seek cursor survives
// deletion; each pass uses at most128 mutations and never scans URL history.
func (s *ResidentTrapFamily) CleanupEvents(ctx context.Context, after []byte) ([]byte, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return nil, 0, s.failure
	}
	prefix := residentTrapKey(s.key, "event/")
	rows, err := s.engine.Scan(ctx, prefix, after, 128)
	if err != nil {
		return nil, 0, err
	}
	var changes []Mutation
	cursor := bytes.Clone(after)
	for _, row := range rows {
		if len(row.Key) != len(prefix)+8 {
			return nil, 0, fmt.Errorf("invalid family event key")
		}
		if readResidentSequence(row.Key[len(prefix):]) > s.checkpoint {
			break
		}
		changes = append(changes, Mutation{Record: Record{Key: row.Key}, Delete: true})
		cursor = bytes.Clone(row.Key)
	}
	if len(changes) > 0 {
		if err = s.engine.Commit(ctx, changes); err != nil {
			s.failure = err
			return nil, 0, err
		}
	}
	return cursor, len(changes), nil
}
