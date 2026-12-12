package frontierworker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type accumulationTimingStore struct {
	frontier.FrontierStore
	fail string
}

func (s *accumulationTimingStore) phase(name string) error {
	time.Sleep(20 * time.Millisecond)
	if s.fail == name {
		return errors.New("synthetic accumulation failure")
	}
	return nil
}
func (s *accumulationTimingStore) Outcome(message.FetcherResponse) error { return s.phase("outcome") }
func (s *accumulationTimingStore) ObserveGateway(context.Context, message.CompositeAnalysis, features.URIs) (bool, error) {
	return false, s.phase("gateway")
}
func (s *accumulationTimingStore) ObserveTrap(context.Context, trap.Observation) (bool, error) {
	return false, s.phase("trap")
}
func (s *accumulationTimingStore) StageDiscovery(context.Context, string, []message.FetcherRequest) error {
	return s.phase("stage")
}

type accumulationTimingReport struct {
	report.Writer
	store *accumulationTimingStore
}

type nativeAccumulationTimingStore struct {
	*accumulationTimingStore
	called bool
}

func (s *nativeAccumulationTimingStore) AccumulateAnalysis(context.Context, string, message.CompositeAnalysis, features.URIs) (bool, error) {
	s.called = true
	return false, s.phase("analysis")
}

func TestNativeAccumulationFailureDoesNotReachReportOrStaging(t *testing.T) {
	for _, fail := range []string{"", "analysis"} {
		t.Run(fail, func(t *testing.T) {
			c, err := flow.New(context.Background(), t.Name(), flow.Default(), nil)
			require.NoError(t, err)
			defer c.Close()
			s := &nativeAccumulationTimingStore{accumulationTimingStore: &accumulationTimingStore{fail: fail}}
			w, err := New(Params{Store: s, Flow: c}, "accumulator")
			require.NoError(t, err)
			w.SetPublisherAdmission(true)
			w.SetReporter(accumulationTimingReport{store: s.accumulationTimingStore})
			body, err := json.Marshal(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://timing.test/"}, Success: true}})
			require.NoError(t, err)
			_, err = w.OnMessageContext(context.Background(), types.Message{ID: "synthetic", Message: body})
			if fail == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.True(t, s.called)
			snapshot := c.Snapshot()
			require.EqualValues(t, 1, snapshot.Latencies["frontier_analysis"].Count)
			for _, name := range []string{"frontier_outcome", "frontier_gateway", "frontier_trap"} {
				require.Zero(t, snapshot.Latencies[name].Count)
			}
			for _, name := range []string{"frontier_report", "frontier_stage"} {
				if fail == "" {
					require.EqualValues(t, 1, snapshot.Latencies[name].Count)
				} else {
					require.Zero(t, snapshot.Latencies[name].Count)
				}
			}
		})
	}
}

func (r accumulationTimingReport) Discover(context.Context, []report.URL) error {
	return r.store.phase("report")
}

func TestAccumulationTimingIncludesFailedAndSuccessfulStages(t *testing.T) {
	phases := []string{"outcome", "gateway", "trap", "report", "stage"}
	for _, fail := range append([]string{""}, phases...) {
		t.Run("failure_"+fail, func(t *testing.T) {
			p := flow.Default()
			c, err := flow.New(context.Background(), t.Name(), p, nil)
			require.NoError(t, err)
			defer c.Close()
			s := &accumulationTimingStore{fail: fail}
			w, err := New(Params{Store: s, Flow: c}, "accumulator")
			require.NoError(t, err)
			w.SetPublisherAdmission(true)
			w.SetReporter(accumulationTimingReport{store: s})
			body, err := json.Marshal(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://timing.test/"}, Success: true}, Features: map[string]interface{}{features.UrlField: features.URIs{"http://timing.test/child"}, features.AdversarialField: features.Adversarial{Structure: &trap.Observation{}}}})
			require.NoError(t, err)
			_, err = w.OnMessageContext(context.Background(), types.Message{ID: "synthetic-delivery", Message: body})
			if fail == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, "synthetic accumulation failure")
			}
			snapshot := c.Snapshot()
			require.EqualValues(t, 1, snapshot.Latencies["frontier_accumulate"].Count)
			reached := true
			for _, phase := range phases {
				metric := snapshot.Latencies["frontier_"+phase]
				if reached {
					require.EqualValues(t, 1, metric.Count, phase)
					require.GreaterOrEqual(t, metric.Maximum, 20.0, phase)
				} else {
					require.Zero(t, metric.Count, phase)
				}
				if fail == phase {
					reached = false
				}
			}
		})
	}
}
