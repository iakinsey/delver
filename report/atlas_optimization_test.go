package report

import (
	"bytes"
	"context"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAtlasCacheHitsBypassRenderingAndValidateSnapshot(t *testing.T) {
	_, path, info := atlasFixture(t, 30)
	defer ForgetAtlas(path)
	for _, host := range []int64{0, 2} {
		o := AtlasTileRequest{Snapshot: info.ID, Z: 2, X: 1, Y: 1, SelectedHost: host}
		first, err := AtlasTile(context.Background(), path, o)
		require.NoError(t, err)
		_, key := atlasTileKeys(path, o)
		require.Equal(t, first.PNG, cachedAtlasTile(key))
		// Occupy every render slot. A validated warm tile must still return.
		for i := 0; i < cap(atlasTilePermits); i++ {
			atlasTilePermits <- struct{}{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		next, err := AtlasTile(ctx, path, o)
		cancel()
		for i := 0; i < cap(atlasTilePermits); i++ {
			<-atlasTilePermits
		}
		require.NoError(t, err)
		require.Equal(t, first.PNG, next.PNG)
		stale := o
		stale.Snapshot = "stale"
		_, err = AtlasTile(context.Background(), path, stale)
		require.Error(t, err)
		require.Contains(t, err.Error(), "snapshot changed")
	}
	// A warm cache cannot serve a deleted/replaced snapshot.
	require.NoError(t, os.Remove(path))
	_, err := AtlasTile(context.Background(), path, AtlasTileRequest{Snapshot: info.ID})
	require.Error(t, err)
}

func TestAtlasQueuedRenderInvalidationAndCancellation(t *testing.T) {
	_, path, info := atlasFixture(t, 30)
	defer ForgetAtlas(path)
	for i := 0; i < cap(atlasTilePermits); i++ {
		atlasTilePermits <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := AtlasTile(ctx, path, AtlasTileRequest{Snapshot: info.ID, Z: 4, X: 3, Y: 3, SelectedHost: 2})
		done <- err
	}()
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	for i := 0; i < cap(atlasTilePermits); i++ {
		<-atlasTilePermits
	}
	// Stop a request after epoch capture but before opening the snapshot.
	for i := 0; i < cap(atlasTileReadPermits); i++ {
		atlasTileReadPermits <- struct{}{}
	}
	entered := make(chan struct{})
	probe := &atlasReadContext{Context: context.Background(), entered: entered}
	go func() {
		_, err := AtlasTile(probe, path, AtlasTileRequest{Snapshot: info.ID, Z: 4, X: 3, Y: 3, SelectedHost: 2})
		done <- err
	}()
	<-entered
	ForgetAtlas(path)
	for i := 0; i < cap(atlasTileReadPermits); i++ {
		<-atlasTileReadPermits
	}
	require.Error(t, <-done)
	key, selected := atlasTileKeys(path, AtlasTileRequest{Snapshot: info.ID, Z: 4, X: 3, Y: 3, SelectedHost: 2})
	require.Empty(t, cachedAtlasTile(key))
	require.Empty(t, cachedAtlasTile(selected))
	require.Empty(t, atlasTilePermits)
	require.Empty(t, atlasTileReadPermits)
}

func TestAtlasGenerationTransactionRollbackAtEveryWritePhase(t *testing.T) {
	s, path, info := atlasFixture(t, 30)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, phase := range []string{"Writing spatial index", "Indexing network geometry", "Rendering network overview"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := s.GenerateAtlas(ctx, path, "cancelled", DefaultAtlasOptions(), func(p string) {
				if p == phase {
					cancel()
				}
			})
			require.ErrorIs(t, err, context.Canceled)
			current, err := os.ReadFile(path)
			require.NoError(t, err)
			require.True(t, bytes.Equal(original, current))
			matches, err := filepath.Glob(path + ".*.tmp*")
			require.NoError(t, err)
			require.Empty(t, matches)
			got, err := ReadAtlasInfo(context.Background(), path)
			require.NoError(t, err)
			require.Equal(t, info.ID, got.ID)
		})
	}
}

func BenchmarkAtlasCachedTiles(b *testing.B) {
	_, path, info := atlasFixture(b, 140)
	defer ForgetAtlas(path)
	for _, host := range []int64{0, 2} {
		name := "neutral"
		if host != 0 {
			name = "highlighted"
		}
		b.Run(name, func(b *testing.B) {
			o := AtlasTileRequest{Snapshot: info.ID, Z: 3, X: 3, Y: 3, SelectedHost: host}
			_, err := AtlasTile(context.Background(), path, o)
			require.NoError(b, err)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := AtlasTile(context.Background(), path, o)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Done is evaluated by the bounded lookup select after capturing the epoch.
type atlasReadContext struct {
	context.Context
	once    sync.Once
	entered chan struct{}
}

func (c *atlasReadContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestAtlasHighlightedCacheIsPixelIdenticalAndBounded(t *testing.T) {
	_, path, info := atlasFixture(t, 50)
	defer ForgetAtlas(path)
	for _, z := range []int{0, 1, 3, 6, 10} {
		o := AtlasTileRequest{Snapshot: info.ID, Z: z, SelectedHost: 2}
		first, err := AtlasTile(context.Background(), path, o)
		require.NoError(t, err)
		warm, err := AtlasTile(context.Background(), path, o)
		require.NoError(t, err)
		require.Equal(t, first.PNG, warm.PNG)
		ForgetAtlas(path)
		fresh, err := AtlasTile(context.Background(), path, o)
		require.NoError(t, err)
		require.Equal(t, first.PNG, fresh.PNG)
	}
	// Highlighted and neutral entries share, rather than multiply, the cap.
	for i := int64(1); i <= 50; i++ {
		_, err := AtlasTile(context.Background(), path, AtlasTileRequest{Snapshot: info.ID, SelectedHost: i})
		require.NoError(t, err)
	}
	atlasTiles.Lock()
	bytes, entries := atlasTiles.bytes, atlasTiles.order.Len()
	atlasTiles.Unlock()
	require.LessOrEqual(t, bytes, atlasTileBytes)
	require.LessOrEqual(t, entries, 256)
}
