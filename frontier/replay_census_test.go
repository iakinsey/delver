package frontier

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestReplayCensusUsesAuthoritativeRecordsDespiteMissingPendingIndex(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, e)
	defer s.Close()
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://a.test/"}))
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://b.test/"}))
	rows, _, e := s.Pending(context.Background(), "", 128)
	require.NoError(t, e)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Delete([]byte(index(rows[0]))) }))
	var out bytes.Buffer
	result, e := s.ReplayPrimaryCandidates(context.Background(), &out, nil)
	require.NoError(t, e)
	require.True(t, result.Complete)
	require.EqualValues(t, 2, result.Records)
	require.EqualValues(t, 2, result.Active)
	require.EqualValues(t, 1, result.MissingPending)
	require.Zero(t, result.MissingIndexes)
	require.Equal(t, 2, bytes.Count(out.Bytes(), []byte{'\n'}))
}

func TestReplayCensusSeparatesDispatchedWorkAndStaleScheduling(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, e)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://active.test/"}))
	rows, _, e := s.Pending(context.Background(), "", 128)
	require.NoError(t, e)
	c := rows[0]
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		c.State = "dispatched"
		if e := tx.Delete([]byte(index(c))); e != nil {
			return e
		}
		// Deliberately retain the old scheduling entries as a legacy defect.
		return write(tx, "u/"+c.Request.URI, c)
	}))
	var out bytes.Buffer
	result, e := s.ReplayPrimaryCandidates(context.Background(), &out, nil)
	require.NoError(t, e)
	require.Zero(t, result.MissingPending)
	require.EqualValues(t, 1, result.Active)
	require.EqualValues(t, 1, result.StaleIndexes["b"])
	require.EqualValues(t, 1, result.StaleIndexes["fb"])
	require.EqualValues(t, 1, result.States["dispatched"])
}

func TestReplayPrimaryCensusRejectsBlockedRecords(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	uri := "http://blocked-census.test/"
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: uri}))
	var output bytes.Buffer
	result, err := s.ReplayPrimaryCandidates(context.Background(), &output, nil, func(value string) bool { return value == uri })
	require.Error(t, err)
	require.Contains(t, err.Error(), "sanitized")
	require.False(t, result.Complete)
	require.NotContains(t, output.String(), uri)
}

func TestProtectedPrimaryCohortPreservesSourceAndFiltersBeforeEmission(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	allowed, blocked := "http://allowed-cohort.test/page", "http://blocked-cohort.test/"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: allowed, Origin: blocked, ScopeRoot: blocked, Depth: 2, Hops: 3}))
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: blocked}))
	var before bytes.Buffer
	source, err := s.ReplayPrimaryCandidates(ctx, &before, nil)
	require.NoError(t, err)
	var output bytes.Buffer
	result, err := s.ReplayProtectedPrimaryCohort(ctx, &output, nil, func(raw string) bool { return raw == blocked })
	require.NoError(t, err)
	require.True(t, result.Complete)
	require.EqualValues(t, 2, result.Records)
	require.EqualValues(t, 1, result.Emitted)
	require.EqualValues(t, 1, result.OmittedBlocked)
	require.EqualValues(t, 1, result.ProjectedReferences)
	require.NotContains(t, output.String(), blocked)
	var record ReplayPrimaryRecord
	require.NoError(t, json.Unmarshal(output.Bytes(), &record))
	require.Positive(t, record.ID)
	require.Equal(t, "allowed-cohort.test", record.Site)
	require.Equal(t, "http://allowed-cohort.test", record.HTTPOrigin)
	require.Equal(t, 2, record.Candidate.Request.Depth)
	require.Equal(t, 3, record.Candidate.Request.Hops)
	require.True(t, record.Candidate.NormalPinned)
	require.Empty(t, record.Candidate.Request.Origin)
	require.Empty(t, record.Candidate.Request.ScopeRoot)
	require.Len(t, record.Ordering, 3)
	var after bytes.Buffer
	unchanged, err := s.ReplayPrimaryCandidates(ctx, &after, nil)
	require.NoError(t, err)
	require.Equal(t, source.LogicalSHA256, unchanged.LogicalSHA256)
	require.Equal(t, before.String(), after.String(), "projection must not mutate the baseline")
}
