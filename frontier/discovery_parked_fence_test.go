package frontier

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestParkedAcknowledgmentUsesCurrentProtectionFence(t *testing.T) {
	for _, target := range []string{"source.test", "trap.test"} {
		t.Run(target, func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: t.TempDir()})
			require.NoError(t, err)
			defer s.Close()
			p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			require.NoError(t, err)
			defer p.Close()
			s.SetProtection(p)
			request := message.FetcherRequest{URI: "http://trap.test/page", Origin: "http://source.test/", ScopeRoot: "http://source.test/"}
			require.NoError(t, s.StageDiscovery(ctx, "parked-fence", []message.FetcherRequest{request}))
			key := fmt.Sprintf("staged/%x/00000000", sha256.Sum256([]byte("parked-fence")))
			_, err = p.Trigger("http://"+target+"/", "synthetic", "crawl", "run", 0)
			require.ErrorIs(t, err, protection.ErrBlocked)
			err = s.checkpointDiscovery(ctx, []discoveryEntry{{key: key, request: request, parked: true}}, "", key, 0)
			if target == "trap.test" {
				require.ErrorIs(t, err, protection.ErrChanged)
				_, err = s.DrainDiscovery(ctx, 128)
				require.NoError(t, err)
				require.NoError(t, s.view(func(tx *badger.Txn) error {
					_, err := tx.Get([]byte("trap/staged/trap.test/" + key))
					require.ErrorIs(t, err, badger.ErrKeyNotFound)
					return nil
				}))
			} else {
				require.NoError(t, err)
				require.NoError(t, s.view(func(tx *badger.Txn) error {
					var saved message.FetcherRequest
					err := read(tx, "trap/staged/trap.test/"+key, &saved)
					require.NoError(t, err)
					require.Empty(t, saved.Origin)
					require.Empty(t, saved.ScopeRoot)
					return nil
				}))
			}
		})
	}
}
