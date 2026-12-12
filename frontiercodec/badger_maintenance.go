package frontiercodec

import (
	"context"
	"encoding/json"
)

// These diagnostics run only under closed laboratory ownership. They are not
// part of worker interfaces or an automatic production maintenance policy.
func (s *Badger) StorageMetrics() string {
	tables := s.db.Tables()
	var bytes int64
	levels := map[int]int{}
	for _, t := range tables {
		bytes += int64(t.OnDiskSize)
		levels[t.Level]++
	}
	raw, _ := json.Marshal(map[string]interface{}{"sst_files": len(tables), "sst_bytes": bytes, "levels": levels})
	return string(raw)
}
func (s *Badger) CompactStoredRange(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Badger exposes no per-transaction cancellation for Flatten. Check before
	// and after the supported call, and between physical owners in the CLI.
	if err := s.db.Flatten(1); err != nil {
		return err
	}
	return ctx.Err()
}

// StorageFingerprint streams a single committed snapshot; values are hashed
// in place, with no retained-history collection or repeated iterator setup.
func (s *Badger) StorageFingerprint(ctx context.Context) (TransferProof, error) {
	return s.WalkSnapshot(ctx, nil)
}
