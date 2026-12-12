package queue

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/stretchr/testify/require"
)

func TestFilePreparationDoesNotHoldDispatchLock(t *testing.T) {
	q := testFileQueue(t)
	q.putLock.Lock()
	done := make(chan error, 1)
	go func() { done <- q.Put(types.Message{Message: []byte(`{"uri":"http://fixture.invalid/"}`)}, 0) }()
	// A prepared file waits for the publication lock, remains invisible to
	// candidate selection, and cannot return success before publication.
	prepared := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		files, err := os.ReadDir(q.path)
		require.NoError(t, err)
		for _, f := range files {
			if strings.HasSuffix(f.Name(), writingSuffix) {
				prepared = true
			}
		}
		if prepared {
			break
		}
		time.Sleep(time.Millisecond)
	}
	q.putLock.Unlock()
	require.NoError(t, <-done)
	require.True(t, prepared, "file preparation waited for the dispatch lock")
	m, err := q.next()
	require.NoError(t, err)
	require.NoError(t, q.EndTransaction(*m, true))
}

func TestConcurrentFilePublicationHonorsCapacity(t *testing.T) {
	q := testFileQueue(t)
	q.maxSize = 7
	const producers = 32
	errs := make(chan error, producers)
	var wg sync.WaitGroup
	for i := 0; i < producers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- q.Put(types.Message{Message: []byte(`{}`)}, 0) }()
	}
	wg.Wait()
	close(errs)
	committed := 0
	for err := range errs {
		if err == nil {
			committed++
		} else {
			require.Contains(t, err.Error(), "capacity")
		}
	}
	require.Equal(t, q.maxSize, committed)
	require.Equal(t, int64(q.maxSize), q.Len())
	files, err := filepath.Glob(filepath.Join(q.path, "*"+writingSuffix))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestPreparedFileCannotPublishAfterStop(t *testing.T) {
	q := testFileQueue(t)
	q.putLock.Lock()
	done := make(chan error, 1)
	go func() { done <- q.Put(types.Message{Message: []byte(`{}`)}, 0) }()
	deadline := time.Now().Add(2 * time.Second)
	prepared := false
	for time.Now().Before(deadline) {
		files, err := filepath.Glob(filepath.Join(q.path, "*"+writingSuffix))
		require.NoError(t, err)
		if len(files) > 0 {
			prepared = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.NoError(t, q.Stop())
	q.putLock.Unlock()
	err := <-done
	require.Error(t, err)
	require.Contains(t, err.Error(), "stopped")
	require.True(t, prepared)
	require.Zero(t, q.Len())
	files, err := filepath.Glob(filepath.Join(q.path, "*"+writingSuffix))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestPreparedFileSuppressedByLateQuarantine(t *testing.T) {
	q := testFileQueue(t)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	q.SetProtection(policy)
	q.putLock.Lock()
	done := make(chan error, 1)
	go func() { done <- q.Put(types.Message{Message: []byte(`{"uri":"http://blocked.test/"}`)}, 0) }()
	prepared := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		files, err := filepath.Glob(filepath.Join(q.path, "*"+writingSuffix))
		require.NoError(t, err)
		if len(files) > 0 {
			prepared = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	q.putLock.Unlock()
	require.NoError(t, <-done)
	require.True(t, prepared)
	require.Zero(t, q.Len())
	files, err := filepath.Glob(filepath.Join(q.path, "*"+writingSuffix))
	require.NoError(t, err)
	require.Empty(t, files)
}
