package worker

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type completionBoundaryQueue struct {
	*auditQueue
	fail      bool
	committed atomic.Bool
}

func (q *completionBoundaryQueue) EndTransaction(_ types.Message, success bool) error {
	q.ack <- success
	if q.fail {
		return errors.New("controlled input acknowledgment failure")
	}
	q.committed.Store(true)
	return nil
}

type completionBoundaryWorker struct {
	input   *completionBoundaryQueue
	fail    bool
	commits atomic.Int64
}

func (w *completionBoundaryWorker) OnMessage(types.Message) (interface{}, error) {
	if w.fail {
		return nil, errors.New("controlled completion receipt failure")
	}
	return message.FetcherRequest{URI: "https://fixture.test/"}, nil
}
func (w *completionBoundaryWorker) OnCommit(types.Message) error {
	if !w.input.committed.Load() {
		return errors.New("cleanup ran before durable acknowledgment")
	}
	w.commits.Add(1)
	return nil
}
func (w *completionBoundaryWorker) OnComplete() {}
func TestObjectCleanupRequiresProcessingAndInputCommit(t *testing.T) {
	for _, mode := range []string{"success", "receipt failure", "acknowledgment failure", "publication failure"} {
		t.Run(mode, func(t *testing.T) {
			input := &completionBoundaryQueue{auditQueue: &auditQueue{ch: make(chan types.Message, 1), ack: make(chan bool, 1)}, fail: mode == "acknowledgment failure"}
			processor := &completionBoundaryWorker{input: input, fail: mode == "receipt failure"}
			output := &auditQueue{}
			if mode == "publication failure" {
				output.putErr = errors.New("controlled output failure")
			}
			manager := NewWorkerManager(processor, input, output).(*workerManager)
			done := make(chan error, 1)
			manager.SetObserver(func(_ types.Message, _ []types.Message, err error) { done <- err })
			go manager.Start()
			defer manager.Stop()
			input.ch <- types.Message{ID: "delivery", MessageType: types.FetcherResponseType}
			select {
			case err := <-done:
				if mode == "success" {
					if err != nil || processor.commits.Load() != 1 {
						t.Fatal(err, processor.commits.Load())
					}
				} else if err == nil || processor.commits.Load() != 0 {
					t.Fatal("failed delivery deleted its response object", mode, err, processor.commits.Load())
				}
			case <-time.After(time.Second):
				t.Fatal("manager did not settle delivery")
			}
		})
	}
}
