package frontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
	"time"
)

func TestPublicationScanSkipsBlockedURLWithoutHidingAllowedPage(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			params := StoreParams{Path: t.TempDir()}
			if repeated {
				r := repetition.Default()
				params.RepeatedPages = &r
			}
			s, err := OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			ctx := context.Background()
			for _, uri := range []string{"http://example.test/a", "http://example.test/b"} {
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
			}
			p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			require.NoError(t, err)
			defer p.Close()
			require.NoError(t, p.Update(1, []protection.List{{ID: "url-only", Name: "synthetic", Enabled: true, Updated: time.Now(), Refresh: "6h", Entries: []protection.Entry{{Value: "http://example.test/a"}}}}, nil))
			s.SetProtection(p)
			calls := 0
			page, err := s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 16, func(r message.FetcherRequest) (bool, error) {
				calls++
				require.Equal(t, "http://example.test/b", r.URI)
				return true, nil
			})
			require.NoError(t, err)
			require.Len(t, page.Candidates, 1)
			require.Equal(t, "http://example.test/b", page.Candidates[0].Request.URI)
			require.Equal(t, 1, calls)
			require.Zero(t, page.HostDeferred)
		})
	}
}
func TestPublicationScanCapacityErrorPreservesPendingWork(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://pending.test/"}))
	before, err := s.Counts()
	require.NoError(t, err)
	fault := errors.New("admission snapshot unavailable")
	_, err = s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 16, func(message.FetcherRequest) (bool, error) { return false, fault })
	require.ErrorIs(t, err, fault)
	after, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, before, after)
	page, err := s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 16, func(message.FetcherRequest) (bool, error) { return true, nil })
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
}
