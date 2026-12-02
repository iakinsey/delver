package worker

import (
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
	"github.com/stretchr/testify/require"
)

type capacityWakeWorker struct {
	mu      sync.Mutex
	changed chan struct{}
	entered chan struct{}
}

func (w *capacityWakeWorker) Wakeup() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.changed
}
func (w *capacityWakeWorker) OnMessage(types.Message) (interface{}, error) {
	w.entered <- struct{}{}
	return nil, nil
}
func (w *capacityWakeWorker) OnComplete() {}

func TestJobManagerUsesOptionalAdmissionWakeup(t *testing.T) {
	w := &capacityWakeWorker{changed: make(chan struct{}), entered: make(chan struct{}, 8)}
	manager := NewJobManager(Protect(w, nil, false), nil, 10*time.Second)
	go manager.Start()
	defer manager.Stop()
	select {
	case <-w.entered:
	case <-time.After(time.Second):
		t.Fatal("initial publisher job not delivered")
	}
	w.mu.Lock()
	close(w.changed)
	w.changed = make(chan struct{})
	w.mu.Unlock()
	select {
	case <-w.entered:
	case <-time.After(time.Second):
		t.Fatal("publisher waited for its polling interval after capacity release")
	}
	require.Empty(t, w.entered)
}
