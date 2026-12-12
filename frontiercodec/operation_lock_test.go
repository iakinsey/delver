package frontiercodec

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestOperationPreparationWaitCancellationAndIndependentKeys(t *testing.T) {
	l := &Lab{}
	release := l.lockOperation("busy")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if unlock, err := l.lockOperationContext(ctx, "busy"); !errors.Is(err, context.DeadlineExceeded) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("blocked waiter returned %v", err)
	}
	independent, err := l.lockOperationContext(context.Background(), "independent")
	if err != nil {
		t.Fatal(err)
	}
	independent()
	release()
	l.operationMu.Lock()
	defer l.operationMu.Unlock()
	if len(l.operations) != 0 {
		t.Fatalf("leaked %d preparation lock entries", len(l.operations))
	}
}
