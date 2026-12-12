package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
)

func TestNativeSourceRestoreRetainsHostRoutingWithoutInventingObservations(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	params := StoreParams{Path: t.TempDir(), RepeatedPages: &settings}
	initial, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, initial.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	policy, err := protection.Open(filepath.Join(t.TempDir(), "protection.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	source.SetProtection(policy)
	epoch := repetition.SettingsEpoch(settings)
	const large = int64(9007199254740993)
	parent := "https://repeated.source.test/new-page"
	other := "https://normal.source.test/new-page"
	window := []repetition.Observation{{URI: "https://repeated.source.test/observed", Family: "family", Event: "real-event", Eligible: true, Timestamp: 42}}
	host := repeatedSite{Host: repetition.Host{Site: "source.test", Epoch: epoch}, Window: window}
	family := repetition.FamilyState{Family: repetition.Family{ID: "family", Epoch: epoch, Confirmed: true, SupportSites: 3}}
	rows := []ReplayDetectorRecord{}
	for key, value := range map[string]interface{}{"repeated/site/source.test": host, "repeated/family/family": family, "repeated/page/" + repeatedPageKey(other): repeatedPage{ID: large, URI: other, Site: "source.test", Epoch: epoch, Event: "old-event", Timestamp: 40}} {
		raw, e := json.Marshal(value)
		require.NoError(t, e)
		rows = append(rows, ReplayDetectorRecord{Key: key, Value: raw})
	}
	require.NoError(t, source.RestoreNativeEvidence(ctx, "fixture", "metadata", rows))
	refs, err := source.RestoreNativeSourceReferences(ctx, []string{parent, other, parent})
	require.NoError(t, err)
	require.Equal(t, large, refs[other])
	require.Equal(t, large+1, refs[parent])
	again, err := source.RestoreNativeSourceReferences(ctx, []string{parent, other})
	require.NoError(t, err)
	require.Equal(t, refs, again)
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var got repeatedSite
		require.NoError(t, read(tx, "repeated/site/source.test", &got))
		require.Equal(t, window, got.Window)
		var page repeatedPage
		require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(parent), &page))
		require.Zero(t, page.Timestamp)
		require.Empty(t, page.Event)
		require.Equal(t, "unavailable", page.Reason)
		classifier := newRepeatedClassifier(source.store, tx)
		repeated, e := classifier.source(refs[parent])
		require.NoError(t, e)
		require.True(t, repeated)
		normal, e := classifier.source(refs[other])
		require.NoError(t, e)
		require.False(t, normal)
		return nil
	}))
	require.NoError(t, source.store.update(func(tx *badger.Txn) error {
		var p repeatedPage
		require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(parent), &p))
		p.Family = "retired-family"
		if e := write(tx, "repeated/page/"+repeatedPageKey(parent), p); e != nil {
			return e
		}
		return write(tx, fmt.Sprintf("repeated/source/%020d", p.ID), p)
	}))
	cursor := ""
	refreshed := 0
	for turn := 0; ; turn++ {
		next, n, done, e := source.RefreshNativeSourceRouting(ctx, cursor, 1)
		require.NoError(t, e)
		require.LessOrEqual(t, n, 1)
		refreshed += n
		cursor = next
		if done {
			break
		}
		require.Less(t, turn, 4)
	}
	require.Equal(t, 2, refreshed)
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var p repeatedPage
		require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(parent), &p))
		require.Equal(t, refs[parent], p.ID)
		require.Equal(t, "family", p.Family)
		var host repeatedSite
		require.NoError(t, read(tx, "repeated/site/source.test", &host))
		require.Equal(t, window, host.Window)
		return nil
	}))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = source.RestoreNativeSourceReferences(canceled, []string{"https://cancelled.test/"})
	require.ErrorIs(t, err, context.Canceled)
	_, err = policy.Trigger(parent, "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	_, err = source.RestoreNativeSourceReferences(ctx, []string{parent})
	require.ErrorIs(t, err, protection.ErrBlocked)
}
