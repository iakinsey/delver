package application

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

type finalPressureProbe struct{ active atomic.Int64 }

func (p *finalPressureProbe) Performance() map[string]int64 {
	return map[string]int64{"origin_executing": p.active.Load()}
}

func TestFinalSnapshotRefreshesSettledResourcesWithoutAdaptiveEvaluation(t *testing.T) {
	ctx := context.Background()
	definition := DefaultCrawlDefinition()
	definition.Name = "Final pressure"
	definition.Seeds = []string{"https://fixture.test/"}
	app, err := CompileCrawl(t.TempDir(), "final-pressure", definition)
	require.NoError(t, err)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	app.Config.HTTPClient.Protection = policy
	app.Workers = nil
	controller, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	require.NoError(t, err)
	defer controller.Close()
	controller.Evaluate(time.Now(), flow.Pressure{InspectionReservedBytes: 1 << 20, InspectionActive: 1, ResourceMetrics: map[string]map[string]int64{"probe": {"origin_executing": 1}}})
	probe := &finalPressureProbe{}
	prepared := &preparedApplication{app: app, resources: map[string]interface{}{"probe": probe}, flow: controller}
	control := &runtimeControl{prepared: prepared}
	require.Equal(t, int64(1<<20), control.snapshot().Fetch.Pressure.InspectionReservedBytes)
	final := control.finalSnapshot()
	require.Zero(t, final.Fetch.Pressure.InspectionReservedBytes)
	require.Zero(t, final.Fetch.Pressure.InspectionActive)
	require.Zero(t, final.Fetch.Pressure.ResourceMetrics["probe"]["origin_executing"])
	require.Equal(t, int64(1<<20), controller.Snapshot().Pressure.InspectionReservedBytes, "final reporting must not run adaptive evaluation or change its history")
}
