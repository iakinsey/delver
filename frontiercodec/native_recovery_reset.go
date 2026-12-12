package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
)

const recoveryResetKey = "native/recovery-reset"

// ResetLegacyRecoveryIndexes is an explicit offline upgrade of the isolated
// format-4 derived recovery indexes. Primary identities, pending/head ordering,
// receipts, outcomes, origin pacing and captured ledgers are untouched. It is
// not invoked by startup; callers must stop the experimental workers first.
func (l *Lab) ResetLegacyRecoveryIndexes(ctx context.Context, owner Owner) error {
	prefixes := []string{"native/counts", "native/count-migration", "native/site-active/", "native/active/", "native/reserved/", "native/retry/", "native/parked/", dispatchedPrefix, dispatchedReadyKey}
	type reset struct {
		Version   int `json:"version"`
		Namespace int `json:"namespace"`
	}
	for {
		complete := false
		err := l.WithOwner(owner, func(e Engine) error {
			state := reset{Version: nativeCounterFormat}
			raw, err := e.Get(ctx, []byte(recoveryResetKey))
			if err == nil {
				if err = json.Unmarshal(raw, &state); err != nil {
					return err
				}
			} else if errors.Is(err, ErrNotFound) {
				version := 0
				if raw, err = e.Get(ctx, []byte("native/counts")); err == nil {
					var counts NativeCounts
					if err = json.Unmarshal(raw, &counts); err != nil {
						return err
					}
					version = counts.Version
				} else if errors.Is(err, ErrNotFound) {
					if raw, err = e.Get(ctx, []byte("native/count-migration")); err == nil {
						var p nativeCountProgress
						if err = json.Unmarshal(raw, &p); err != nil {
							return err
						}
						version = p.Counts.Version
					} else if !errors.Is(err, ErrNotFound) {
						return err
					}
				} else {
					return err
				}
				if version == 0 || version == nativeCounterFormat {
					complete = true
					return nil
				}
				if version != 4 {
					return errors.New("unsupported native recovery-index upgrade")
				}
			} else {
				return err
			}
			if state.Version != nativeCounterFormat || state.Namespace < 0 || state.Namespace > len(prefixes) {
				return errors.New("invalid native recovery-index reset cursor")
			}
			if state.Namespace == len(prefixes) {
				complete = true
				return e.Commit(ctx, []Mutation{{Record: Record{Key: []byte(recoveryResetKey)}, Delete: true}})
			}
			rows, err := e.Scan(ctx, []byte(prefixes[state.Namespace]), nil, 127)
			if err != nil {
				return err
			}
			changes := make([]Mutation, 0, len(rows)+1)
			for _, row := range rows {
				changes = append(changes, Mutation{Record: Record{Key: row.Key}, Delete: true})
			}
			if len(rows) < 127 {
				state.Namespace++
			}
			raw, err = json.Marshal(state)
			if err != nil {
				return err
			}
			changes = append(changes, Mutation{Record: Record{[]byte(recoveryResetKey), raw}})
			return e.Commit(ctx, changes)
		})
		if err != nil || complete {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
	}
}
