package originfrontier

import (
	"context"
	"errors"
)

func (q *PagedQueue) CheckpointReports(ctx context.Context) error {
	receiver := q.reportReceiver.Load()
	if receiver == nil {
		return errors.New("report receiver required")
	}
	// Periodic maintenance copies a bounded committed prefix. Explicit report
	// barriers and protection cleanup still release the read mark and perform
	// their complete checkpoint; FULL write durability is unchanged.
	result, err := receiver.MaintainWAL(ctx)
	q.checkpointPasses.Add(1)
	q.checkpointBusy.Store(result.Busy)
	q.checkpointFrames.Store(result.Frames)
	q.checkpointApplied.Store(result.Applied)
	q.signalReports()
	return err
}
