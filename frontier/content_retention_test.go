package frontier

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/features"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestEvidenceReplayPreservesRepeatedFamiliesAndMeasurements(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	baseline := repeatedTestStore(t, settings)
	evidence := repeatedTestStore(t, settings)
	policy, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer policy.Close()
	for epoch := 0; epoch < 3; epoch++ {
		for network := 0; network < 6; network++ {
			for member := 0; member < 3; member++ {
				host := fmt.Sprintf("network-%d-member-%d.test", network, member)
				body := repeatedBody(fmt.Sprintf("content-%d", network))
				if network >= 3 {
					body = repeatedBody(fmt.Sprintf("independent-%d-%d", network, member))
				}
				c, links := repeatedFixture(host, body, epoch+1)
				c.Features[features.UrlField] = links
				clean, e := content.Prepare(c, string(c.RequestID), settings, policy, false)
				require.NoError(t, e)
				require.NotContains(t, clean.Features, "text")
				// The same serialized input type used by stored-history replay.
				require.NoError(t, baseline.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
				require.NoError(t, evidence.AnalyzeRepeated(ctx, string(c.RequestID), clean, links, 0))
			}
		}
	}
	before, e := baseline.RepeatedPages(ctx, "", "", 100)
	require.NoError(t, e)
	after, e := evidence.RepeatedPages(ctx, "", "", 100)
	require.NoError(t, e)
	require.Equal(t, before.Coverage, after.Coverage)
	require.Equal(t, before.Families, after.Families)
	for network := 0; network < 6; network++ {
		for member := 0; member < 3; member++ {
			host := fmt.Sprintf("network-%d-member-%d.test", network, member)
			first, activeBefore := repeatedActive(t, baseline, host)
			second, activeAfter := repeatedActive(t, evidence, host)
			require.Equal(t, activeBefore, activeAfter)
			// Wall-clock ingestion timestamps differ between independent stores.
			first.LastLive, second.LastLive = 0, 0
			require.Equal(t, first, second)
		}
	}
}
