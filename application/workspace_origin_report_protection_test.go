package application

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/stretchr/testify/require"
)

func TestOriginReportPreparationPurgesCurrentBlocksAndPreservesUnrelatedMetadata(t *testing.T) {
	ctx := context.Background()
	ledger, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer ledger.Close()
	require.NoError(t, ledger.Discover(ctx, []report.URL{{URI: "https://allowed.test/"}, {URI: "https://restricted.test/page"}, {URI: "https://feed.test/exact"}, {URI: "https://feed.test/other"}}))
	policy := protection.RecoveryPolicy{Entries: []protection.Entry{{Value: "https://feed.test/exact"}}, Targets: []protection.Target{{Site: "restricted.test"}}}
	require.Error(t, ledger.VerifyPurged(ctx, policy.Entries, policy.Targets))
	for replay := 0; replay < 2; replay++ {
		require.NoError(t, prepareOriginReportProtection(ctx, ledger, policy))
	}
	counts, err := ledger.Counts(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, counts.Known)
	require.NoError(t, ledger.VerifyPurged(ctx, policy.Entries, policy.Targets))
}
