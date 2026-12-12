package integration

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/originfrontier/delivery"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
)

type forwardingWorker struct {
	commits   atomic.Int64
	committed chan struct{}
}

func (f *forwardingWorker) OnMessage(m types.Message) (interface{}, error) {
	return message.FetcherRequest{URI: "http://fixture.test/output"}, nil
}
func (f *forwardingWorker) OnComplete() {}
func (f *forwardingWorker) OnCommit(m types.Message) error {
	f.commits.Add(1)
	f.committed <- struct{}{}
	return nil
}
func TestOrdinaryWorkerUsesAtomicNativeHop(t *testing.T) {
	root := t.TempDir()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	hub, err := delivery.OpenLog(filepath.Join(root, "pipeline.log"))
	if err != nil {
		t.Fatal(err)
	}
	in, err := hub.Queue("input", 100, 3, p)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Stop()
	out, err := hub.Queue("output", 100, 3, p)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Stop()
	if err = in.Start(); err != nil {
		t.Fatal(err)
	}
	if err = out.Start(); err != nil {
		t.Fatal(err)
	}
	w := &forwardingWorker{committed: make(chan struct{}, 1)}
	manager := worker.NewWorkerManager(w, in, out)
	go manager.Start()
	defer manager.Stop()
	m, err := types.NewMessage(message.FetcherRequest{URI: "http://fixture.test/input"}, types.FetcherRequestType)
	if err != nil {
		t.Fatal(err)
	}
	if err = in.Put(m, 0); err != nil {
		t.Fatal(err)
	}
	var got types.Message
	select {
	case got = <-out.GetChannel():
	case <-time.After(3 * time.Second):
		t.Fatal("native output not delivered")
	}
	select {
	case <-w.committed:
	case <-time.After(3 * time.Second):
		t.Fatal("worker commit callback not called")
	}
	if w.commits.Load() != 1 {
		t.Fatal("duplicate worker commit")
	}
	activity := manager.(interface{ Activity() worker.Activity }).Activity()
	if activity.Errors != 0 {
		t.Fatalf("manager acknowledged native delivery twice: %+v", activity)
	}
	counts, err := in.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["completed"] != 1 || counts["pending"] != 0 {
		t.Fatal(counts)
	}
	if err = out.EndTransaction(got, true); err != nil {
		t.Fatal(err)
	}
}
