package originfrontier

import (
	"context"
	"testing"

	"github.com/iakinsey/delver/protection"
)

func TestNativeCleanupCountersForwardOperationProgress(t *testing.T) {
	q := &PagedQueue{}
	var total int64
	ctx := protection.WithCleanupReporter(context.Background(), func(n int64) { total += n })
	for phase := range q.cleanupRecords {
		q.noteNativeCleanup(ctx, phase, int64(phase+1))
	}
	// Detector cleanup already reports through its context, so forwarding must
	// count its records once without dropping or recursively calling progress.
	child := protection.WithCleanupReporter(ctx, func(n int64) { q.noteNativeCleanup(ctx, cleanupEvidence, n) })
	protection.CleanupScanned(child, 3)
	if total != int64(len(q.cleanupRecords)*(len(q.cleanupRecords)+1)/2)+3 || q.cleanupRecords[cleanupEvidence].Load() != 6 || q.cleanupRecords[cleanupReceipts].Load() != 5 {
		t.Fatal("incorrect cleanup progress", total, q.cleanupRecords[cleanupEvidence].Load(), q.cleanupRecords[cleanupReceipts].Load())
	}
}
