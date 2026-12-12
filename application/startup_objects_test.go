package application

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/types"
	"github.com/stretchr/testify/require"
)

type startupReferenceSource struct {
	calls int
	keys  []types.UUID
	err   error
}

func (s *startupReferenceSource) ReferencedObjects() ([]types.UUID, error) {
	s.calls++
	return s.keys, s.err
}

type customStartupReconciler struct {
	keys  map[types.UUID]bool
	calls int
}

func (s *customStartupReconciler) Reconcile(keys map[types.UUID]bool) error {
	s.calls++
	s.keys = keys
	return nil
}

func TestStartupObjectsEmptyStoreSkipsHistoryButNonemptyPreservesLiveObjects(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "objects")
	store := objectstore.NewFilesystemObjectStore(objectstore.FilesystemObjectStoreParams{Path: directory})
	source := &startupReferenceSource{}
	resources := map[string]interface{}{"objects": store, "requests": source}
	require.NoError(t, reconcileStartupObjects(resources))
	require.Zero(t, source.calls)
	retained, orphan := types.NewV4(), types.NewV4()
	_, err := store.Put(retained, bytes.NewBufferString("harmless retained fixture"))
	require.NoError(t, err)
	_, err = store.Put(orphan, bytes.NewBufferString("harmless orphan fixture"))
	require.NoError(t, err)
	source.keys = []types.UUID{retained}
	require.NoError(t, reconcileStartupObjects(resources))
	require.Equal(t, 1, source.calls)
	f, err := store.Get(retained)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = store.Get(orphan)
	require.True(t, os.IsNotExist(err))
}

func TestStartupObjectsCustomStoresAndUnreadableReferencesRemainConservative(t *testing.T) {
	store := &customStartupReconciler{}
	source := &startupReferenceSource{keys: []types.UUID{"retained"}}
	resources := map[string]interface{}{"objects": store, "requests": source}
	require.NoError(t, reconcileStartupObjects(resources))
	require.Equal(t, 1, store.calls)
	require.True(t, store.keys["retained"])
	source.err = errors.New("unreadable delivery")
	require.NoError(t, reconcileStartupObjects(resources))
	require.Equal(t, 1, store.calls)
}
