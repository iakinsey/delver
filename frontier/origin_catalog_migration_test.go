package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestOriginCatalogPreparationResumesAndTracksConcurrentMutations(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
	s, err := OpenStore(params)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for n := 0; n < 140; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%03d.test/", n), Depth: 5}))
	}
	state, err := s.PrepareOriginCatalog(ctx, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Records)
	require.Equal(t, "building", state.Phase)
	// Add behind the persisted cursor, and change an already migrated record.
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://aaa.test/", Depth: 1}))
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://site-000.test/", Depth: 0}))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.PrepareOriginCatalog(cancelled, 128)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	for state.Phase != "ready" {
		before := state.Records
		state, err = s.PrepareOriginCatalog(ctx, 128)
		require.NoError(t, err)
		require.LessOrEqual(t, state.Records-before, int64(128))
	}
	model := &originCatalogModel{db: s.db}
	legacy, _, err := s.Pending(ctx, "", 256)
	require.NoError(t, err)
	require.Len(t, legacy, 141)
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		for _, c := range legacy {
			id, err := model.exactID(tx, c.Request.URI)
			require.NoError(t, err)
			require.EqualValues(t, c.Sequence, id, "verified legacy sequences become stable URL identities")
			var got Candidate
			require.NoError(t, catalogRead(tx, catalogID("mc/url/", id), &got))
			require.Equal(t, c, got)
		}
		return nil
	}))
	match := func(uri string) bool { return strings.HasPrefix(uri, "http://site-000.test") }
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	got, _, err := model.candidates(ctx, "host_diverse", 0, time.Now().UnixNano(), 256, 4096, nil)
	require.NoError(t, err)
	require.Len(t, got, 140)
	require.NoError(t, InspectMetadata(ctx, s.db, func(raw []byte) error { return nil }))
}

func TestOriginCatalogPreparationRejectsDuplicateLegacySequences(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for _, uri := range []string{"http://a.test/", "http://b.test/"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	rows, _, err := s.Pending(ctx, "", 128)
	require.NoError(t, err)
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
		c := rows[1]
		c.Sequence = rows[0].Sequence
		return write(tx, "u/"+c.Request.URI, c)
	}))
	_, err = s.PrepareOriginCatalog(ctx, 128)
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate legacy URL sequence")
	// An unsuccessful chunk cannot publish its cursor or partially built IDs.
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		state, err := readOriginCatalogMigration(tx)
		require.NoError(t, err)
		require.Zero(t, state.Version)
		return nil
	}))
}

func TestOriginCatalogUnsupportedPreparationFormatRejectsOpen(t *testing.T) {
	params := StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
	s, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
		return write(tx, originCatalogMigrationKey, OriginCatalogMigration{Version: 99, Phase: "ready"})
	}))
	require.NoError(t, s.Close())
	_, err = OpenStore(params)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported origin catalog format")
}

func TestOriginCatalogPreparationDoesNotCopyAlreadyBlockedWork(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for _, uri := range []string{"http://blocked.test/", "http://allowed.test/"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	require.NoError(t, p.Update(p.Configuration().Revision, []protection.List{{ID: "fixture", Name: "Fixture", Enabled: true, Updated: time.Now(), Refresh: "6h", Entries: []protection.Entry{{Domain: true, Value: "blocked.test"}}}}, p.Configuration().Rules))
	s.SetProtection(p)
	state, err := s.PrepareOriginCatalog(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, "ready", state.Phase)
	model := originCatalogModel{db: s.db}
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		_, err := model.exactID(tx, "http://blocked.test/")
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		_, err = model.exactID(tx, "http://allowed.test/")
		require.NoError(t, err)
		return nil
	}))
}

func TestOriginCatalogTracksDurablePublicationAndCompletionBeforeAck(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://delivery.test/"}))
	_, err = s.PrepareOriginCatalog(ctx, 128)
	require.NoError(t, err)
	state, err := s.VerifyOriginCatalog(ctx, 128)
	require.NoError(t, err)
	require.True(t, state.Verified)
	rows, _, err := s.Pending(ctx, "", 128)
	require.NoError(t, err)
	c, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	model := originCatalogModel{db: s.db}
	assertState := func(want string) {
		t.Helper()
		require.NoError(t, s.db.View(func(tx *badger.Txn) error {
			var legacy, projected Candidate
			if err := read(tx, "u/"+c.Request.URI, &legacy); err != nil {
				return err
			}
			id, err := model.exactID(tx, c.Request.URI)
			if err != nil {
				return err
			}
			if err := catalogRead(tx, catalogID("mc/url/", id), &projected); err != nil {
				return err
			}
			require.Equal(t, legacy, projected)
			require.Equal(t, want, legacy.State)
			return nil
		}))
	}
	assertState("reserved")
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, HTTPCode: 200, Success: true}))
	assertState("completed")
	require.NoError(t, s.Published(c))
	assertState("completed")
	ready, _, err := model.candidates(ctx, "breadth_first", 0, time.Now().UnixNano(), 128, 4096, nil)
	require.NoError(t, err)
	require.Empty(t, ready)
}
