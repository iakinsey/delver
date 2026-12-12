package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/repetition"
)

// PreparedRepeatedAdvance is a storage primitive for an already selected family,
// not a complete delivery. Site membership, source identities, routing and
// cross-shard receipts must commit before a worker can acknowledge analysis.
type PreparedRepeatedAdvance struct {
	PreviousDigest, Digest string
	Family                 repetition.FamilyState
	key                    string
	header                 familyHeader
	parts                  map[string][]byte
}

func (s FamilyParts) LoadRepeated(ctx context.Context, key string) (repetition.FamilyState, string, error) {
	var f repetition.FamilyState
	raw, digest, err := s.Load(ctx, key)
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	return f, digest, err
}

// Matching a related page needs its prototype, not all retained observations.
func (s FamilyParts) RepeatedPrototype(ctx context.Context, key string) (repetition.Profile, error) {
	var f struct {
		Prototype *repetition.Profile `json:"prototype"`
	}
	raw, _, err := s.LoadFields(ctx, key, "prototype")
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err != nil {
		return repetition.Profile{}, err
	}
	if f.Prototype == nil {
		return repetition.Profile{}, errors.New("repeated family prototype missing")
	}
	return *f.Prototype, nil
}

func (s FamilyParts) PrepareRepeatedAdvance(ctx context.Context, key string, p repetition.Profile, epoch string, settings repetition.Settings) (PreparedRepeatedAdvance, error) {
	var out PreparedRepeatedAdvance
	if err := settings.Validate(); err != nil {
		return out, err
	}
	f, digest, err := s.LoadRepeated(ctx, key)
	if err != nil {
		return out, err
	}
	f = repetition.ObserveFamily(f, p, epoch, settings)
	raw, err := json.Marshal(f)
	if err != nil {
		return out, err
	}
	header, parts, err := splitFamily(raw)
	if err != nil {
		return out, err
	}
	return PreparedRepeatedAdvance{PreviousDigest: digest, Digest: header.Digest, Family: f, key: key, header: header, parts: parts}, nil
}

func (s FamilyParts) CommitRepeatedAdvance(ctx context.Context, key, operation string, p PreparedRepeatedAdvance) (string, error) {
	if key != p.key || p.header.Digest == "" {
		return "", errors.New("prepared repeated family owner mismatch")
	}
	return s.applyPrepared(ctx, key, p.header, p.parts, p.PreviousDigest, operation)
}
