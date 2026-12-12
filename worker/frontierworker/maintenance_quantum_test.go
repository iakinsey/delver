package frontierworker

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

type quantumStore struct {
	frontier.FrontierStore
	phases []string
	limits []int
	fail   string
}

func (s *quantumStore) phase(name string, n int) error {
	s.phases = append(s.phases, name)
	s.limits = append(s.limits, n)
	time.Sleep(12 * time.Millisecond)
	if s.fail == name {
		return errors.New("maintenance failure")
	}
	return nil
}
func (s *quantumStore) MaintainRepeatedRouting(context.Context, int) error {
	return s.phase("routing", 128)
}
func (s *quantumStore) FlushRepeated(context.Context, repetition.Writer) error {
	return s.phase("projection", 128)
}
func (s *quantumStore) DrainParked(_ context.Context, n int) error   { return s.phase("parked", n) }
func (s *quantumStore) DrainRetries(_ context.Context, n int) error  { return s.phase("retries", n) }
func (s *quantumStore) DrainRecrawls(_ context.Context, n int) error { return s.phase("recrawls", n) }
func (s *quantumStore) DrainDiscovery(_ context.Context, n int) (int, error) {
	return 0, s.phase("discovery", n)
}

type fullQuantumQueue struct{ queue.Queue }

func (fullQuantumQueue) Len() int64 { return 10000 }

func TestMaintenanceQuantumProgressesWithFullQueue(t *testing.T) {
	ctx := context.Background()
	s := &quantumStore{}
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	require.NoError(t, err)
	defer c.Close()
	w, err := New(Params{Store: s, Output: fullQuantumQueue{}, LowWater: 16, Window: 32, BatchSize: 16}, "publisher")
	require.NoError(t, err)
	w.SetPublisherAdmission(true)
	w.SetReporter(&projectionOwnerReport{})
	w.Flow = c
	for n := 0; n < 6; n++ {
		require.NoError(t, w.publish(ctx))
		require.Len(t, s.phases, n+1)
	}
	require.Equal(t, []string{"discovery", "routing", "projection", "parked", "retries", "recrawls"}, s.phases)
	require.Equal(t, []int{16, 128, 128, 16, 128, 128}, s.limits)
	snapshot := c.Snapshot()
	require.EqualValues(t, 6, snapshot.Latencies["publisher_maintenance"].Count)
	require.EqualValues(t, 1, snapshot.Latencies["publisher_maintenance_cycle"].Count)
	require.GreaterOrEqual(t, snapshot.Latencies["publisher_maintenance_cycle_work"].Maximum, 72.0)
	require.GreaterOrEqual(t, snapshot.Latencies["publisher_maintenance_cycle"].Maximum, snapshot.Latencies["publisher_maintenance_cycle_work"].Maximum)
}
func TestMaintenanceQuantumRetriesFailedPhase(t *testing.T) {
	s := &quantumStore{}
	w := &Worker{Params: Params{Store: s}, Kind: "publisher", publisherAdmission: true}
	require.NoError(t, w.maintainPublication(context.Background()))
	s.fail = "routing"
	require.Error(t, w.maintainPublication(context.Background()))
	require.Equal(t, 1, w.maintenanceCursor)
	s.fail = ""
	require.NoError(t, w.maintainPublication(context.Background()))
	require.Equal(t, []string{"discovery", "routing", "routing"}, s.phases)
	require.Equal(t, 2, w.maintenanceCursor)
}
func TestMaintenanceQuantumKeepsCustomResourceFallback(t *testing.T) {
	s := &quantumStore{}
	w := &Worker{Params: Params{Store: s}, Kind: "publisher", Reporter: &projectionOwnerReport{}}
	require.NoError(t, w.maintainPublication(context.Background()))
	require.Equal(t, []string{"routing", "projection", "parked", "retries", "recrawls", "discovery"}, s.phases)
}

func TestMaintenanceQuantumCapsNativeDiscoveryTransaction(t *testing.T) {
	for _, native := range []bool{false, true} {
		s := &quantumStore{}
		w := &Worker{Params: Params{Store: s, BatchSize: 256}, Kind: "publisher", publisherAdmission: native}
		require.NoError(t, w.runPublicationMaintenancePhase(context.Background(), 5))
		require.NoError(t, w.runPublicationMaintenancePhase(context.Background(), 2))
		want := 256
		if native {
			want = 128
		}
		require.Equal(t, []int{want, want}, s.limits)
	}
}
