package history

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestPlainRewriteCommitFenceAndOrphanCleanup(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "results.jsonl")
	original := []byte("{\"text\":\"synthetic body\"}\n")
	require.NoError(t, os.WriteFile(path, original, 0600))
	denied := errors.New("injected commit failure")
	e := Rewrite(context.Background(), path, func([]byte) ([]byte, bool, error) { return []byte("{}\n"), true, nil }, func() error { return denied })
	require.Error(t, e)
	raw, e := os.ReadFile(path)
	require.NoError(t, e)
	require.Equal(t, original, raw)
	orphan := path + ".history-rewrite-interrupted"
	unrelated := filepath.Join(root, "unrelated.json")
	require.NoError(t, os.WriteFile(orphan, []byte("{}\n"), 0600))
	require.NoError(t, os.WriteFile(unrelated, []byte("{}\n"), 0600))
	require.NoError(t, Recover(path))
	_, e = os.Stat(orphan)
	require.True(t, os.IsNotExist(e))
	_, e = os.Stat(unrelated)
	require.NoError(t, e)
	require.NoError(t, Rewrite(context.Background(), path, func([]byte) ([]byte, bool, error) { return []byte("{}\n"), true, nil }))
	raw, e = os.ReadFile(path)
	require.NoError(t, e)
	require.Equal(t, []byte("{}\n"), raw)
	require.False(t, Segmented(path))
}
