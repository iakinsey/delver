package protection

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOriginCheckDoesNotWidenURLBlocks(t *testing.T) {
	p, err := Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer p.Close()
	lists := []List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []Entry{{Value: "blocked.test", Domain: true}, {Value: "http://url-only.test/"}, {Value: "http://page-only.test/restricted"}}}}
	require.NoError(t, p.Update(p.Configuration().Revision, lists, p.Configuration().Rules))
	for _, uri := range []string{"http://blocked.test/", "https://sub.blocked.test:8443/"} {
		require.ErrorIs(t, p.CheckOrigin(uri), ErrBlocked)
	}
	for _, uri := range []string{"http://url-only.test/", "http://page-only.test/", "http://allowed.test/"} {
		require.NoError(t, p.CheckOrigin(uri))
	}
	require.ErrorIs(t, p.Check("http://url-only.test/"), ErrBlocked)
	require.NoError(t, p.Check("http://url-only.test/allowed"))
	require.ErrorIs(t, p.Check("http://page-only.test/restricted"), ErrBlocked)
	require.NoError(t, p.Check("http://page-only.test/other"))
}

func TestOriginWriteGuardRetainsURLScopeAndDomainQuarantines(t *testing.T) {
	p, err := Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer p.Close()
	lists := []List{{ID: "scope", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []Entry{{Value: "http://url-only.test/"}, {Value: "domain-block.test", Domain: true}}}}
	require.NoError(t, p.Update(p.Configuration().Revision, lists, p.Configuration().Rules))
	writes := 0
	require.NoError(t, p.GuardOrigin("http://url-only.test/", func() error { writes++; return nil }))
	require.Equal(t, 1, writes)
	require.ErrorIs(t, p.Guard("http://url-only.test/", func() error { writes++; return nil }), ErrBlocked)
	require.ErrorIs(t, p.GuardOrigin("http://sub.domain-block.test/", func() error { writes++; return nil }), ErrBlocked)
	require.Equal(t, 1, writes)
	require.NoError(t, p.Guard("http://url-only.test/allowed", func() error { writes++; return nil }))
	require.Equal(t, 2, writes)
}
