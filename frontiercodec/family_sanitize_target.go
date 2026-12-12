package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

// PrepareCompactTrapSanitization preserves eligible observations while removing
// blocked locations. It publishes a sanitized checkpoint and a retirement job
// together; old URI-bearing parts/events remain an explicitly pending cleanup
// until PrepareCompactFamilyRemovalPass finishes. No URL work is removed.
// The caller must select a family and pin its expected header generation.
func PrepareCompactTrapSanitization(ctx context.Context, reader Reader, key, expected string, match func(string) bool) (CompactFamilyRemovalTarget, error) {
	return prepareCompactTrapSanitization(ctx, reader, key, expected, match, false)
}

// PrepareCompactTrapProtection also retires an already matched historical
// part/event when the current window is clean. It preserves that current
// window; adjacency or family membership never adds a destination block.
func PrepareCompactTrapProtection(ctx context.Context, reader Reader, key, expected string, match func(string) bool) (CompactFamilyRemovalTarget, error) {
	return prepareCompactTrapSanitization(ctx, reader, key, expected, match, true)
}

func prepareCompactTrapSanitization(ctx context.Context, reader Reader, key, expected string, match func(string) bool, retireMatchedHistory bool) (CompactFamilyRemovalTarget, error) {
	if reader == nil || match == nil || !strings.HasPrefix(key, "trap/family/") || expected == "" {
		return CompactFamilyRemovalTarget{}, errors.New("selected trap family, generation, pinned reader and matcher required")
	}
	if err := ctx.Err(); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	out := CompactFamilyRemovalTarget{JobKey: []byte("native/family-cleanup/" + familyHash([]byte(key)))}
	if raw, err := reader.Get(ctx, out.JobKey); err == nil {
		var job familyCleanup
		if err := json.Unmarshal(raw, &job); err != nil {
			return CompactFamilyRemovalTarget{}, err
		}
		// Never replace a durable selection with another rewrite. The operation
		// must finish this target before reassessing any newly changed policy.
		if job.Key != key {
			return CompactFamilyRemovalTarget{}, errors.New("family cleanup target changed")
		}
		return out, nil
	} else if !errors.Is(err, ErrNotFound) {
		return CompactFamilyRemovalTarget{}, err
	}
	storage := FamilyParts{evidenceCodecReader{reader}}
	header, err := storage.header(ctx, familyPrefix(key))
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if header.Digest != expected {
		return CompactFamilyRemovalTarget{}, ErrReadChanged
	}
	directory, err := reader.Get(ctx, familyDirectoryKey(key))
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	var recorded string
	if err := json.Unmarshal(directory, &recorded); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if recorded != key {
		return CompactFamilyRemovalTarget{}, errors.New("family directory changed")
	}
	family, digest, err := storage.LoadTrap(ctx, key)
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if digest != expected {
		return CompactFamilyRemovalTarget{}, ErrReadChanged
	}
	raw, err := json.Marshal(family)
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	clean, changed, err := protection.SanitizeJSON(raw, match)
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if !changed && !retireMatchedHistory {
		out.JobKey = nil
		return out, nil
	}
	var remaining trap.Family
	if clean != nil {
		if err := json.Unmarshal(clean, &remaining); err != nil {
			return CompactFamilyRemovalTarget{}, err
		}
	}
	if len(remaining.Observations) == 0 {
		return PrepareCompactFamilyRemovalTarget(ctx, reader, key, expected, family.Signature)
	}
	// Match the retained protection cleanup: URI-derived novelty hashes cannot
	// be selectively attributed after observations are removed.
	if changed {
		remaining.URLs = nil
	}
	if remaining.ID != family.ID || !equalU64(remaining.Signature, family.Signature) || len(remaining.Signature) != 64 {
		return CompactFamilyRemovalTarget{}, errors.New("sanitization changed trap identity")
	}
	sequence := uint64(1)
	if header.TrapLog != nil {
		sequence = header.TrapLog.Sequence
	}
	checkpoint, err := json.Marshal(trapLogCheckpoint{Version: 1, Sequence: sequence, Family: remaining})
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	// The cleanup root is a new checkpoint, not an extension of old event
	// bodies. New observations continue from this exact durable generation.
	digest = familyHash(checkpoint)
	next := familyHeader{Digest: digest, TrapLog: &trapLogHeader{Version: 1, Sequence: sequence, Checkpoint: sequence, CheckpointDigest: digest, ID: remaining.ID, Signature: append([]uint64(nil), remaining.Signature...)}}
	head, err := json.Marshal(next)
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	job, err := json.Marshal(familyCleanup{Key: key, Generation: digest, RetainHead: true})
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	buffer := newBufferedEngine(evidenceCodecReader{reader})
	if err := buffer.Commit(ctx, []Mutation{
		{Record: Record{Key: []byte(familyPrefix(key) + "head"), Value: head}},
		{Record: Record{Key: trapLogKey(key, "checkpoint"), Value: checkpoint}},
		{Record: Record{Key: bytes.Clone(out.JobKey), Value: job}},
		{Record: Record{Key: []byte(familyPrefix(key) + "compact-match")}, Delete: true},
		{Record: Record{Key: []byte(familyPrefix(key) + "compact-status")}, Delete: true},
	}); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if err := incrementNative(ctx, buffer, "native/evidence-routing"); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	for _, row := range buffer.writes {
		out.Mutations = append(out.Mutations, row)
	}
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if err := ctx.Err(); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	return out, nil
}
