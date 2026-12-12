package frontier

import (
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestReplayPrimaryProjectionDoesNotDiscardAllowedDestinationForBlockedSource(t *testing.T) {
	match := protection.NewMatcher([]protection.Entry{{Value: "blocked.test", Domain: true}}, nil).Matches
	row := ReplayPrimaryRecord{ID: 123, Candidate: Candidate{Repeated: true, Sequence: 99, State: "pending", Request: message.FetcherRequest{URI: "https://allowed.test/path", Origin: "https://blocked.test/", ScopeRoot: "https://blocked.test/", Depth: 3, Hops: 2}}}
	projected, kept, err := ProtectReplayPrimary(row, match)
	require.NoError(t, err)
	require.True(t, kept)
	require.Equal(t, row.ID, projected.ID)
	require.Equal(t, row.Candidate.Sequence, projected.Candidate.Sequence)
	require.Equal(t, 3, projected.Candidate.Request.Depth)
	require.Equal(t, 2, projected.Candidate.Request.Hops)
	require.Empty(t, projected.Candidate.Request.Origin)
	require.Empty(t, projected.Candidate.Request.ScopeRoot)
	require.True(t, projected.Candidate.NormalPinned)
	require.False(t, projected.Candidate.Repeated)
	row.Candidate.Request.URI = "https://blocked.test/path"
	_, kept, err = ProtectReplayPrimary(row, match)
	require.NoError(t, err)
	require.False(t, kept)
	_, _, err = ProtectReplayPrimary(row, nil)
	require.Error(t, err)
}
