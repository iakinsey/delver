package queue

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTimerAdmissionWakeDuringBackpressureIsNotLost(t *testing.T) {
	var mu sync.Mutex
	changed := make(chan struct{})
	captured := make(chan struct{}, 8)
	q := NewTimerQueue(TimerQueueParams{Delay: 10 * time.Second, Wakeup: func() <-chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		captured <- struct{}{}
		return changed
	}})
	require.NoError(t, q.Start())
	defer q.Stop()
	select {
	case <-captured:
	case <-time.After(time.Second):
		t.Fatal("timer did not capture admission notification")
	}
	// The timer is blocked delivering its first job. A capacity release now
	// must trigger another job without waiting for the ten-second poll.
	mu.Lock()
	close(changed)
	changed = make(chan struct{})
	mu.Unlock()
	for i := 0; i < 2; i++ {
		select {
		case <-q.GetChannel():
		case <-time.After(time.Second):
			t.Fatal("admission release lost while publisher was busy")
		}
	}
	// Stop must also unblock a notification with no receiving worker.
	mu.Lock()
	close(changed)
	changed = make(chan struct{})
	mu.Unlock()
	require.NoError(t, q.Stop())
}

func TestTimerWithoutAdmissionHookRetainsPolling(t *testing.T) {
	q := NewTimerQueue(TimerQueueParams{Delay: 10 * time.Millisecond})
	require.NoError(t, q.Start())
	defer q.Stop()
	for i := 0; i < 2; i++ {
		select {
		case <-q.GetChannel():
		case <-time.After(time.Second):
			t.Fatal("ordinary timer stopped polling")
		}
	}
}
