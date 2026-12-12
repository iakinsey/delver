package frontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryDrainsKnownLegacyBacklogAtFullFrontier(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, unknown := range []int{127, 255, 4095} {
			t.Run(fmt.Sprintf("native=%t/unknown=%d", native, unknown), func(t *testing.T) {
				ctx := context.Background()
				params := StoreParams{Path: t.TempDir(), MaxPending: 1}
				s, err := OpenStore(params)
				require.NoError(t, err)
				defer func() { require.NoError(t, s.Close()) }()
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://known.test/page"}))
				rows, _, err := s.Pending(ctx, "", 1)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				known := rows[0].Request
				require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: known, Success: true}))
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://held.test/page"}))
				requests := make([]message.FetcherRequest, unknown+1)
				for i := range requests {
					requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://new.test/%03d", i)}
				}
				requests[unknown] = known
				// Stage before activation: this is a pre-existing backlog, not a new
				// discovery that native coalescing can suppress at its write boundary.
				require.NoError(t, s.StageDiscovery(ctx, "legacy-backlog", requests))
				if native {
					activateOriginFixture(t, s)
				}
				window := 128
				if unknown > 255 {
					window = 4096
				}
				n := 0
				for pass := 0; pass < (unknown+window)/window; pass++ {
					consumed, err := s.DrainDiscovery(ctx, window)
					require.NoError(t, err)
					n += consumed
				}
				require.Equal(t, 1, n, "a terminal duplicate needs no free admission slot")
				counts, err := s.Counts()
				require.NoError(t, err)
				require.EqualValues(t, 1, counts["pending_and_active"])
				require.EqualValues(t, unknown, counts["deferred_discoveries"], "all unknown work must remain durable")
				require.NoError(t, s.Close())
				s, err = OpenStore(params)
				require.NoError(t, err)
				require.NoError(t, s.StageDiscovery(ctx, "legacy-backlog", requests))
				counts, err = s.Counts()
				require.NoError(t, err)
				require.EqualValues(t, unknown, counts["deferred_discoveries"], "replay must not restore the consumed duplicate")
				rows, _, err = s.Pending(ctx, "", 1)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: rows[0].Request, Success: true}))
				n, err = s.DrainDiscovery(ctx, 128)
				require.NoError(t, err)
				require.Equal(t, 1, n)
				counts, err = s.Counts()
				require.NoError(t, err)
				require.EqualValues(t, 1, counts["pending_and_active"])
				require.EqualValues(t, unknown-1, counts["deferred_discoveries"])
			})
		}
	}
}
