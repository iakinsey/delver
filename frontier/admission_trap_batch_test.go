package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestTrapDoesNotDisableUnrelatedAdmissionBatch(t *testing.T) {
	for _, kind := range []string{"trap", "block", "file"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: t.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 4096})
			require.NoError(t, err)
			defer s.Close()
			requests := []message.FetcherRequest{{URI: "http://trap.test/new.pdf", Depth: 1}}
			for n := 0; n < 127; n++ {
				uri := fmt.Sprintf("http://ready-%03d.test/", n)
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 5}))
				requests = append(requests, message.FetcherRequest{URI: uri, Depth: 1})
			}
			require.NoError(t, s.StageDiscovery(ctx, "before-trap-decision", requests))
			switch kind {
			case "trap":
				require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "trap/blocked/trap.test", TrapDecision{}) }))
			case "file":
				s.params.ExcludedExtensions = []string{"pdf"}
			case "block":
				p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
				require.NoError(t, err)
				defer p.Close()
				_, err = p.Trigger("http://trap.test/", "synthetic", "crawl", "run", 0)
				require.ErrorIs(t, err, protection.ErrBlocked)
				s.SetProtection(p)
			}

			before := s.db.MaxVersion()
			count, err := s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			require.Equal(t, 128, count)
			commits := s.db.MaxVersion() - before
			t.Logf("commits=%d", commits)
			require.LessOrEqual(t, commits, uint64(3), "one trap forced unrelated records into synchronous per-record publication")
			if kind == "trap" {
				counts, err := s.Counts()
				require.NoError(t, err)
				require.EqualValues(t, 1, counts["trap_parked"])
				require.NoError(t, s.RestoreTrap(ctx, "trap.test"))
				require.NoError(t, s.DrainParked(ctx, 128))
				count, err = s.DrainDiscovery(ctx, 128)
				require.NoError(t, err)
				require.Equal(t, 1, count)
				require.NoError(t, s.StageDiscovery(ctx, "before-trap-decision", requests))
				counts, err = s.Counts()
				require.NoError(t, err)
				require.Zero(t, counts["deferred_discoveries"])
			}
		})
	}
}
