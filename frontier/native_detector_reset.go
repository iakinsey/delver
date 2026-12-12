package frontier

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dgraph-io/badger/v3"
)

// Keep numeric page/source references, replay receipts and cumulative coverage.
// The native snapshot replaces only authoritative detector state and lookups.
// Positions are persisted: append namespaces instead of reordering them.
var nativeRetiredDetectorPrefixes = []string{"trap/allow/", "trap/blocked/", "trap/family/", "trap/band/", "trap/gateway/", "trap/gateway-member/", "repeated/band/", "repeated/bucket/", "repeated/family/", "repeated/site/", "repeated/member/", "analysis/completed/"}

type nativeDetectorResetCursor struct {
	Prefix int
	After  string
}

func (s *MigrationSource) HasRetiredDetectorState(ctx context.Context) (found bool, err error) {
	err = s.store.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for _, prefix := range nativeRetiredDetectorPrefixes {
			if err := ctx.Err(); err != nil {
				return err
			}
			it.Seek([]byte(prefix))
			if it.ValidForPrefix([]byte(prefix)) {
				found = true
				return nil
			}
		}
		return nil
	})
	return
}

// ResetNativeDetectorState runs only after workspace verification that native
// owns the complete migrated history. Replaying an overlay without removing
// retired rows would resurrect exemptions, exclusions or family memberships
// that were removed after activation.
func (s *MigrationSource) ResetNativeDetectorState(ctx context.Context, after string, limit int) (next string, scanned int, done bool, err error) {
	if err = ctx.Err(); err != nil {
		return after, 0, false, err
	}
	if limit < 1 || limit > 128 {
		return after, 0, false, errors.New("detector reset requires 1–128 records")
	}
	cursor := nativeDetectorResetCursor{}
	if after != "" {
		if err = json.Unmarshal([]byte(after), &cursor); err != nil {
			return after, 0, false, err
		}
	}
	if cursor.Prefix < 0 || cursor.Prefix > len(nativeRetiredDetectorPrefixes) || cursor.Prefix == len(nativeRetiredDetectorPrefixes) && cursor.After != "" {
		return after, 0, false, errors.New("invalid detector reset cursor")
	}
	for cursor.Prefix < len(nativeRetiredDetectorPrefixes) && scanned < limit {
		var n int
		var complete bool
		cursor.After, n, complete, err = s.resetNativeRetiredPrefix(ctx, nativeRetiredDetectorPrefixes[cursor.Prefix], cursor.After, limit-scanned)
		if err != nil {
			return after, scanned, false, err
		}
		scanned += n
		if complete {
			cursor.Prefix++
			cursor.After = ""
		} else {
			break
		}
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		return after, scanned, false, err
	}
	return string(raw), scanned, cursor.Prefix == len(nativeRetiredDetectorPrefixes), nil
}
