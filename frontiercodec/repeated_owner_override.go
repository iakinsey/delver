package frontiercodec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
)

// PrepareRepeatedOwnerExemption changes the existing compact family header.
// The caller owns publication, routing progress, and the durable transaction;
// this preparation neither manufactures observations nor runs a classifier.
func PrepareRepeatedOwnerExemption(ctx context.Context, reader Reader, id string, exempt bool) (RepeatedOwnerTransition, error) {
	if reader == nil {
		return RepeatedOwnerTransition{}, errors.New("family owner reader required")
	}
	if raw, err := hex.DecodeString(id); err != nil || len(raw) != 32 {
		return RepeatedOwnerTransition{}, errors.New("family fingerprint identity required")
	}
	if err := ctx.Err(); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	engine := evidenceCodecReader{reader}
	key := "repeated/family/" + id
	state, previous, err := (repeatedFramesStore{engine}).Load(ctx, key)
	if err != nil {
		return RepeatedOwnerTransition{}, err
	}
	raw, err := reader.Get(ctx, []byte("native/repeated-event-mode/"+id))
	if errors.Is(err, ErrNotFound) {
		return RepeatedOwnerTransition{}, ErrRepeatedEventMigration
	}
	if err != nil {
		return RepeatedOwnerTransition{}, err
	}
	var mode repeatedOwnerMode
	if err := json.Unmarshal(raw, &mode); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	if state.ID != id || mode.Version != 1 || !equalU64(mode.Structure, state.Prototype.Structure) {
		return RepeatedOwnerTransition{}, errors.New("family owner identity or format mismatch")
	}
	if state.Exempt == exempt {
		return RepeatedOwnerTransition{State: state, Replay: true}, nil
	}
	state.Exempt = exempt
	buffer := newBufferedEngine(engine)
	if _, err := (repeatedFramesStore{buffer}).applyOwner(ctx, key, state, previous, "administrative-exemption"); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	out := RepeatedOwnerTransition{State: state}
	refs := newEvidenceReferences(nil)
	for _, row := range buffer.writes {
		out.Mutations = append(out.Mutations, row)
		if err := refs.visit(row); err != nil {
			return RepeatedOwnerTransition{}, err
		}
	}
	repeatedFrameReferences(state, refs.add)
	out.References = refs.sorted()
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if len(out.Mutations) > 128 {
		return RepeatedOwnerTransition{}, errors.New("family exemption exceeds bounded transaction")
	}
	return out, ctx.Err()
}
