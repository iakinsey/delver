package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
)

// CommitStagedEffects is the destination-local ownership transfer primitive.
// Candidate effects, position acknowledgments and the replay receipt commit in
// ONE synchronous database batch. Cross-shard effects must have their own durable
// receipts before this call. The application queue acknowledgment is unchanged.
// Effects are prepared by the caller under its existing generation/protection
// fence; this helper is not a substitute for either fence.
func (l *Lab) CommitStagedEffects(ctx context.Context, owner Owner, receipt, operation string, positions []uint8, effects []Mutation) error {
	_, err := l.commitStagedEffects(ctx, owner, receipt, operation, positions, effects, false)
	return err
}

func (l *Lab) acknowledgeStaged(ctx context.Context, owner Owner, receipt, operation string, positions []uint8) (int, error) {
	return l.commitStagedEffects(ctx, owner, receipt, operation, positions, nil, true)
}

// Destination admissions have already committed. Persist the owning chunk's
// acknowledgment and seek cursor in the same sync rather than syncing the
// cursor separately. A removed chunk needs neither acknowledgment nor a cursor
// advance: seeking after the previous key already skips that absent chunk.
func (l *Lab) acknowledgeStagedCursor(ctx context.Context, owner Owner, receipt, operation string, positions []uint8, cursor []byte) (int, error) {
	if len(cursor) == 0 || !validStageCursor(cursor) || !bytes.Equal(cursor, stageKey(receipt)) {
		return 0, errors.New("staged cursor does not identify acknowledged chunk")
	}
	effects := []Mutation{{Record: Record{[]byte("native/stage-cursor"), cursor}}}
	return l.commitStagedEffects(ctx, owner, receipt, operation, positions, effects, true)
}

func (l *Lab) commitStagedEffects(ctx context.Context, owner Owner, receipt, operation string, positions []uint8, effects []Mutation, tolerateRemoved bool) (int, error) {
	if receipt == "" || operation == "" || len(operation) > 512 || len(positions) == 0 || len(positions) > 128 || len(effects) > 125 {
		return 0, errors.New("bounded staged effects, positions and operation identity required")
	}
	positions = append([]uint8(nil), positions...)
	sort.Slice(positions, func(i, j int) bool { return positions[i] < positions[j] })
	for i, p := range positions {
		if p >= 128 || i > 0 && positions[i-1] == p {
			return 0, errors.New("invalid staged acknowledgment position")
		}
	}
	for _, effect := range effects {
		if len(effect.Key) == 0 || bytes.HasPrefix(effect.Key, []byte("stage/")) || hasReceiptPrefix(effect.Key) {
			return 0, errors.New("effects overlap reserved receipt namespaces")
		}
	}
	raw, err := json.Marshal(struct {
		Positions []uint8
		Effects   []Mutation
	}{positions, effects})
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256(raw)
	op := sha256.Sum256([]byte(receipt + "\x00" + operation))
	opKey := []byte("stage/ack-receipt/" + hex.EncodeToString(op[:]))
	ackKey := append([]byte("stage/ack/"), stageKey(receipt)[len("stage/chunk/"):]...)
	applied := 0
	withOwner := l.WithOwner
	if l.concurrentEvidence.Load() && urlOnlyMutations(effects) {
		withOwner = l.WithURLMutation
	}
	err = withOwner(owner, func(e Engine) error {
		previous, err := e.Get(ctx, opKey)
		if err == nil {
			if !bytes.Equal(previous, digest[:]) {
				return errors.New("staged effects replay changed payload")
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		raw, err := e.Get(ctx, stageKey(receipt))
		if tolerateRemoved && errors.Is(err, ErrNotFound) {
			if _, check := e.Get(ctx, stageReceiptKey(receipt)); check == nil {
				return nil
			} else {
				return check
			}
		}
		if err != nil {
			return err
		}
		var chunk stagedEnvelope
		if err = json.Unmarshal(raw, &chunk); err != nil {
			return err
		}
		if chunk.Version != 5 || chunk.Receipt != receipt {
			return errors.New("invalid staged envelope")
		}
		var ack [16]byte
		previous, err = e.Get(ctx, ackKey)
		if err == nil {
			if len(previous) != len(ack) {
				return errors.New("invalid staged acknowledgment bitmap")
			}
			copy(ack[:], previous)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		present := [128]bool{}
		for _, event := range chunk.Events {
			if event.Position >= 128 || present[event.Position] {
				return errors.New("invalid staged position")
			}
			present[event.Position] = true
		}
		for _, p := range positions {
			if !present[p] || ack[p/8]&(1<<(p%8)) != 0 {
				if tolerateRemoved {
					continue
				}
				return errors.New("position absent or already acknowledged by another operation")
			}
			applied++
			ack[p/8] |= 1 << (p % 8)
		}
		remaining := 0
		for _, event := range chunk.Events {
			if ack[event.Position/8]&(1<<(event.Position%8)) == 0 {
				remaining++
			}
		}
		mutations := append([]Mutation(nil), effects...)
		mutations = append(mutations, Mutation{Record: Record{opKey, digest[:]}})
		if remaining == 0 {
			mutations = append(mutations, Mutation{Record: Record{Key: stageKey(receipt)}, Delete: true}, Mutation{Record: Record{Key: ackKey}, Delete: true})
		} else {
			mutations = append(mutations, Mutation{Record: Record{ackKey, ack[:]}})
		}
		buffer := newBufferedEngine(e)
		if err = buffer.Commit(ctx, mutations); err != nil {
			return err
		}
		chunks := int64(0)
		if remaining == 0 {
			chunks = -1
		}
		if err = adjustStageCounts(ctx, buffer, -int64(applied), chunks); err != nil {
			return err
		}
		return buffer.Flush(ctx)
	})
	if err != nil {
		return 0, err
	}
	return applied, nil
}
