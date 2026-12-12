package originfrontier

import (
	"context"

	"github.com/iakinsey/delver/protection"
)

const (
	cleanupFrames = iota
	cleanupProjection
	cleanupEvidence
	cleanupRouting
	cleanupReceipts
	cleanupReceiptHosts
	cleanupSchedulingMetadata
)

// Fixed counters distinguish cold receipt scans from frame, detector and
// routing cleanup. They count inspected records, not deleted URLs, and do not
// replace the operation's existing progress or contain destination identities.
func (q *PagedQueue) noteNativeCleanup(ctx context.Context, phase int, n int64) {
	q.cleanupRecords[phase].Add(n)
	protection.CleanupScanned(ctx, n)
}
