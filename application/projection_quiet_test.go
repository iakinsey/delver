package application

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestPauseFlushesFinalRepeatedProjectionAcrossBoundedBatches(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 260; n++ {
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("https://site-%03d.test/", n)}}}
		require.NoError(t, s.AnalyzeRepeated(ctx, fmt.Sprint(n), c, nil, 0))
	}
	view, err := s.RepeatedPages(ctx, "", "", 1)
	require.NoError(t, err)
	require.Greater(t, view.Revision, int64(256))
	ledger, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer ledger.Close()
	prepared := &preparedApplication{resources: map[string]interface{}{"frontier": s}, reporting: ledger}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, prepared.flushFinalRepeatedProjection(cancelled), context.Canceled)
	projected, err := ledger.RepeatedRevision(ctx)
	require.NoError(t, err)
	require.Zero(t, projected)
	control := &runtimeControl{prepared: prepared}
	require.NoError(t, control.pause(ctx, true))
	projected, err = ledger.RepeatedRevision(ctx)
	require.NoError(t, err)
	require.Equal(t, view.Revision, projected)
	// Repeated quiescence must not change the target or require new observations.
	require.NoError(t, prepared.flushFinalRepeatedProjection(ctx))
}

func TestFinalRepeatedProjectionFailureRemainsRetryable(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	ledger, err := report.Open(path, false)
	require.NoError(t, err)
	require.NoError(t, ledger.Close())
	prepared := &preparedApplication{resources: map[string]interface{}{"frontier": s}, reporting: ledger}
	require.Error(t, prepared.flushFinalRepeatedProjection(ctx))
	ledger, err = report.Open(path, false)
	require.NoError(t, err)
	defer ledger.Close()
	prepared.reporting = ledger
	require.NoError(t, prepared.flushFinalRepeatedProjection(ctx))
	view, err := s.RepeatedPages(ctx, "", "", 1)
	require.NoError(t, err)
	projected, err := ledger.RepeatedRevision(ctx)
	require.NoError(t, err)
	require.Equal(t, view.Revision, projected)
}
