package frontierworker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/stretchr/testify/require"
)

type timedPublicationState struct {
	queue.Queue
	occupancy int64
	err       error
}

func (q timedPublicationState) PublicationState() (int64, int64, error) {
	time.Sleep(20 * time.Millisecond)
	return q.occupancy, q.occupancy, q.err
}

func TestSelectionTimingIncludesPreparationAndEarlyReturns(t *testing.T) {
	for _, name := range []string{"empty", "full", "error"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := flow.Default()
			c, err := flow.New(ctx, t.Name(), p, nil)
			require.NoError(t, err)
			defer c.Close()
			s, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
			require.NoError(t, err)
			defer s.Close()
			q := timedPublicationState{}
			if name == "full" {
				q.occupancy = int64(p.QueueHardLimit)
			}
			if name == "error" {
				q.err = errors.New("queue read failed")
			}
			w, err := New(Params{Store: s, Output: q, Window: 16, LowWater: 16, BatchSize: 16}, "publisher")
			require.NoError(t, err)
			w.SetFlow(c, p)
			err = w.publishReady(ctx)
			require.ErrorIs(t, err, q.err)
			snapshot := c.Snapshot()
			if name == "full" {
				require.Zero(t, snapshot.Latencies["publisher_selection"].Count, "capacity-only calls must not dilute selection percentiles")
			} else {
				require.EqualValues(t, 1, snapshot.Latencies["publisher_selection"].Count)
				require.GreaterOrEqual(t, snapshot.Latencies["publisher_selection"].Maximum, 20.0)
			}
			if name != "error" {
				require.EqualValues(t, 1, snapshot.Latencies["publisher_capacity"].Count)
				require.GreaterOrEqual(t, snapshot.Latencies["publisher_capacity"].Maximum, 20.0)
			}
		})
	}
}
