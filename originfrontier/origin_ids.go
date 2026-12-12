package originfrontier

import (
	"context"
	"database/sql"
	"errors"
)

// New IDs have a fixed virtual-bucket prefix and a durable 50-bit counter.
// Allocation belongs to the same shard transaction as insertion. Moving a
// physical shard moves its counters; no global allocator or write lock exists.
// Lower legacy IDs remain unchanged during import.
const nativeIDBase uint64 = 1 << 62
const nativeIDMask uint64 = (1 << 50) - 1
const allocatorSchema = `CREATE TABLE IF NOT EXISTS bucket_allocations(bucket INTEGER PRIMARY KEY,next INTEGER NOT NULL CHECK(next>=0));`

func allocateOriginID(ctx context.Context, tx *sql.Tx, bucket int) (uint64, error) {
	var next uint64
	err := tx.QueryRowContext(ctx, `INSERT INTO bucket_allocations(bucket,next) VALUES(?,1) ON CONFLICT(bucket) DO UPDATE SET next=next+1 RETURNING next`, bucket).Scan(&next)
	if err != nil {
		return 0, err
	}
	if next > nativeIDMask {
		return 0, errors.New("virtual bucket ID range exhausted")
	}
	return nativeIDBase + (uint64(bucket) << 50) + next, nil
}
func retainOriginID(ctx context.Context, tx *sql.Tx, bucket int, id uint64) error {
	if id < nativeIDBase {
		return nil
	}
	if (id-nativeIDBase)>>50 != uint64(bucket) {
		return errors.New("imported numeric ID belongs to another virtual bucket")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO bucket_allocations(bucket,next) VALUES(?,?) ON CONFLICT(bucket) DO UPDATE SET next=MAX(next,excluded.next)`, bucket, id&nativeIDMask)
	return err
}
