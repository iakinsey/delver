package frontier

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestReplayStagedCohortPreservesChunksIdentitiesPolicyAndDeletedCursor(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint(native), func(t *testing.T) {
			s, err := OpenStore(StoreParams{Path: t.TempDir()})
			require.NoError(t, err)
			defer s.Close()
			ctx := context.Background()
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://known.test/"}))
			var requests []message.FetcherRequest
			for i := 0; i < 130; i++ {
				requests = append(requests, message.FetcherRequest{URI: fmt.Sprintf("http://allowed.test/%d", i), Origin: "http://source.test/", Depth: 3, Hops: 2})
			}
			requests[0].URI = "HTTP://KNOWN.TEST:80/#fragment"
			requests[7].URI = "http://blocked.test/"
			requests[8].ScopeRoot = "http://blocked.test/root"
			require.NoError(t, s.StageDiscovery(ctx, "source-delivery", requests))
			if native {
				activateOriginFixture(t, s)
			}
			match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
			var output bytes.Buffer
			first, err := s.ReplayStagedCohort(ctx, &output, "", 1, match)
			require.NoError(t, err)
			require.EqualValues(t, 128, first.Inspected)
			require.EqualValues(t, 126, first.Records)
			require.EqualValues(t, 2, first.OmittedBlocked)
			require.EqualValues(t, 1, first.KnownIdentities)
			require.False(t, first.Complete)
			require.NotContains(t, output.String(), "blocked.test")
			scan := bufio.NewScanner(&output)
			require.True(t, scan.Scan())
			var row ReplayStagedRecord
			require.NoError(t, json.Unmarshal(scan.Bytes(), &row))
			require.Equal(t, requests[0], row.Request)
			require.Equal(t, "http://known.test/", row.Canonical)
			require.Equal(t, "known.test", row.Site)
			require.Equal(t, "http://known.test", row.HTTPOrigin)
			require.Positive(t, row.ID)
			require.Equal(t, 128, row.Remaining)
			// Ordinary cleanup removes the previous seek key between passes.
			require.NoError(t, s.PurgeMatching(ctx, func(raw string) bool { return raw == requests[127].URI }))
			output.Reset()
			last, err := s.ReplayStagedCohort(ctx, &output, first.LastKey, 1, match)
			require.NoError(t, err)
			require.True(t, last.Complete)
			require.EqualValues(t, 2, last.Records)
			require.Equal(t, 1, last.Chunks)
		})
	}
}

func TestMigrationSourceStagedExportDoesNotMutateOwnership(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	store, err := OpenStore(params)
	require.NoError(t, err)
	requests := make([]message.FetcherRequest, 257)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://staged-capture.test/%d", i), Origin: "http://source.test/", Depth: 4, Hops: 2}
	}
	require.NoError(t, store.StageDiscovery(ctx, "saved-delivery", requests))
	var baseline bytes.Buffer
	match := func(string) bool { return false }
	expected, err := store.ReplayStagedCohort(ctx, &baseline, "", 2, match)
	require.NoError(t, err)
	counts, err := store.Counts()
	require.NoError(t, err)
	require.NoError(t, store.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	var actual bytes.Buffer
	got, err := source.ReplayStagedCohort(ctx, &actual, "", 2, match)
	require.NoError(t, err)
	require.Equal(t, expected, got)
	require.Equal(t, baseline.Bytes(), actual.Bytes())
	require.NoError(t, source.Close())
	store, err = OpenStore(params)
	require.NoError(t, err)
	defer store.Close()
	after, err := store.Counts()
	require.NoError(t, err)
	require.Equal(t, counts, after, "capture acknowledged or changed authoritative work")
}

func TestReplayStagedCohortRejectsUnknownDataAndBrokenReceipts(t *testing.T) {
	for _, failure := range []string{"unknown", "missing", "count"} {
		t.Run(failure, func(t *testing.T) {
			s, err := OpenStore(StoreParams{Path: t.TempDir()})
			require.NoError(t, err)
			defer s.Close()
			ctx := context.Background()
			require.NoError(t, s.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: "http://allowed.test/"}}))
			var output bytes.Buffer
			state, err := s.ReplayStagedCohort(ctx, &output, "", 1, func(string) bool { return false })
			require.NoError(t, err)
			var row ReplayStagedRecord
			require.NoError(t, json.Unmarshal(output.Bytes(), &row))
			require.NoError(t, s.update(func(tx *badger.Txn) error {
				switch failure {
				case "unknown":
					return tx.Set([]byte(state.LastKey), []byte(`{"uri":"http://allowed.test/","body":"harmless unsupported field"}`))
				case "missing":
					return tx.Delete([]byte(row.Receipt))
				default:
					return write(tx, row.Receipt, 0)
				}
			}))
			output.Reset()
			_, err = s.ReplayStagedCohort(ctx, &output, "", 1, func(string) bool { return false })
			require.Error(t, err)
		})
	}
}
