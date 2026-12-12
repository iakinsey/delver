package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

type ShardOperation struct {
	Owner     Owner
	Mutations []Mutation
}
type ShardCommit struct {
	Shard    int  `json:"shard"`
	Replayed bool `json:"replayed"`
}

// CommitOperation is a prototype of the existing per-destination replay
// contract. Each shard commits its effects and receipt atomically. Partial
// results survive an error; only complete durable coverage returns success.
// The caller must persist the operation identity before invoking this method.
// Ownership epochs fence writes but are not part of the payload digest: a
// receipt remains valid after verified movement to a new owner.
func (l *Lab) CommitOperation(ctx context.Context, operation string, parts []ShardOperation) (committed []ShardCommit, err error) {
	if operation == "" || len(parts) == 0 || len(parts) > 8 {
		return nil, errors.New("operation identity and 1–8 shard parts required")
	}
	seen := map[int]bool{}
	for _, part := range parts {
		if seen[part.Owner.Shard] || len(part.Mutations) > 127 {
			return nil, errors.New("duplicate shard or operation part exceeds bounded commit")
		}
		seen[part.Owner.Shard] = true
		for _, m := range part.Mutations {
			if len(m.Key) == 0 || hasReceiptPrefix(m.Key) {
				return nil, errors.New("reserved receipt namespace")
			}
		}
	}
	id := sha256.Sum256([]byte(operation))
	key := []byte("operation/" + hex.EncodeToString(id[:]))
	for _, part := range parts {
		if err = ctx.Err(); err != nil {
			return committed, err
		}
		payload, e := json.Marshal(part.Mutations)
		if e != nil {
			return committed, e
		}
		digest := sha256.Sum256(payload)
		replayed := false
		withOwner := l.WithOwner
		if l.concurrentEvidence.Load() && urlOnlyMutations(part.Mutations) {
			withOwner = l.WithURLMutation
		}
		err = withOwner(part.Owner, func(engine Engine) error {
			old, e := engine.Get(ctx, key)
			if e == nil {
				if string(old) != string(digest[:]) {
					return fmt.Errorf("operation replay changed shard %d payload", part.Owner.Shard)
				}
				replayed = true
				return nil
			}
			if !errors.Is(e, ErrNotFound) {
				return e
			}
			mutations := append([]Mutation(nil), part.Mutations...)
			mutations = append(mutations, Mutation{Record: Record{append([]byte(nil), key...), digest[:]}})
			return engine.Commit(ctx, mutations)
		})
		if err != nil {
			return committed, err
		}
		committed = append(committed, ShardCommit{part.Owner.Shard, replayed})
	}
	return committed, nil
}
func hasReceiptPrefix(key []byte) bool {
	return len(key) >= len("operation/") && string(key[:len("operation/")]) == "operation/"
}
