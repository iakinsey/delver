package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/trap"
)

// PreparedTrapAdvance is an internal storage prototype for an already selected
// family. Family selection, cross-shard decisions and delivery acknowledgments
// remain the caller's responsibilities; no worker uses this prototype yet.
type PreparedTrapAdvance struct {
	PreviousDigest, Digest          string
	FreshLinks, Redundancy, Novelty float64
	Qualified                       map[string]int
	Eligible                        map[string]bool
	key                             string
	header                          familyHeader
	parts                           map[string][]byte
	logWrites                       []Mutation
}

// PrepareTrapAdvance runs against a pinned committed read view. The existing
// detector reads only the current site's novelty vector; other vectors remain
// immutable references. The ordinary full family export remains unchanged.
func (s FamilyParts) PrepareTrapAdvance(ctx context.Context, key string, o trap.Observation, p trap.Settings) (PreparedTrapAdvance, error) {
	var out PreparedTrapAdvance
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := p.Validate(); err != nil {
		return out, err
	}
	prefix := familyPrefix(key)
	old, err := s.header(ctx, prefix)
	if err != nil {
		return out, err
	}
	if old.TrapLog != nil {
		family, err := s.loadTrapLog(ctx, key, old)
		if err != nil {
			return out, err
		}
		prepared, _, err := prepareTrapLogAdvance(key, old, family, o, p)
		return prepared, err
	}
	selected := &o.Site
	if old.Fields["site_patterns"].Kind == "map" {
		selected = nil
	} // one-time legacy codec conversion
	family, _, err := s.loadTrapFields(ctx, prefix, old, selected)
	if err != nil {
		return out, err
	}
	advanced := trap.AdvanceFamily(family, o, &p)
	next, parts, err := prepareTrapParts(advanced.Family)
	if err != nil {
		return out, err
	}
	if selected != nil && old.Fields["site_patterns"].Kind == "uint64_map" {
		prior := map[string]familyReference{}
		for _, ref := range old.Fields["site_patterns"].Parts {
			prior[ref.Name] = ref
		}
		field := next.Fields["site_patterns"]
		for i, ref := range field.Parts {
			if ref.Name != o.Site {
				previous, ok := prior[ref.Name]
				if !ok {
					return out, errors.New("unprepared site fingerprint")
				}
				field.Parts[i] = previous
			}
		}
		next.Fields["site_patterns"] = field
	}
	raw, err := json.Marshal(next.Fields)
	if err != nil {
		return out, err
	}
	next.Digest = familyHash(raw)
	// Drop temporary placeholders. Unchanged references are verified against the
	// predecessor and never rewritten as nil fingerprints.
	used := map[string]bool{}
	for _, field := range next.Fields {
		for _, ref := range field.Parts {
			used[ref.Hash] = true
		}
	}
	for hash := range parts {
		if !used[hash] {
			delete(parts, hash)
		}
	}
	out = PreparedTrapAdvance{PreviousDigest: old.Digest, Digest: next.Digest, FreshLinks: advanced.FreshLinks, Redundancy: advanced.Redundancy, Novelty: advanced.Novelty, Qualified: advanced.Qualified, Eligible: advanced.Eligible, key: key, header: next, parts: parts}
	return out, nil
}

// CommitTrapAdvance retains the predecessor check and synchronous publication.
// The caller owns the individual physical shard's writer, as for ApplyTrap.
func (s FamilyParts) CommitTrapAdvance(ctx context.Context, key, operation string, p PreparedTrapAdvance) (string, error) {
	if key != p.key || p.header.Digest == "" {
		return "", errors.New("prepared family owner mismatch")
	}
	if p.logWrites != nil {
		if operation == "" {
			return "", errors.New("stable family operation required")
		}
		receipt := []byte(familyPrefix(key) + "receipt/" + familyHash([]byte(operation)))
		if raw, err := s.Engine.Get(ctx, receipt); err == nil {
			if string(raw) != p.Digest {
				return "", errors.New("family replay payload changed")
			}
			return p.Digest, nil
		} else if !errors.Is(err, ErrNotFound) {
			return "", err
		}
		head, err := s.header(ctx, familyPrefix(key))
		if err != nil {
			return "", err
		}
		if head.Digest != p.PreviousDigest {
			return "", ErrReadChanged
		}
		rows := append([]Mutation(nil), p.logWrites...)
		rows = append(rows, Mutation{Record: Record{Key: receipt, Value: []byte(p.Digest)}})
		if err := s.Engine.Commit(ctx, rows); err != nil {
			return "", err
		}
		return p.Digest, nil
	}
	return s.applyPrepared(ctx, key, p.header, p.parts, p.PreviousDigest, operation)
}
