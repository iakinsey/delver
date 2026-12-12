package crawler

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// Deliberately minimal queue: native batch/admission implementations are
// optional. The worker must remain usable with the public queue contract.
type testQueue struct {
	puts int
	fail bool
}

func (*testQueue) Start() error                             { return nil }
func (*testQueue) Stop() error                              { return nil }
func (*testQueue) Prepare() error                           { return nil }
func (*testQueue) GetChannel() chan types.Message           { return nil }
func (*testQueue) EndTransaction(types.Message, bool) error { return nil }
func (*testQueue) Len() int64                               { return 0 }
func (q *testQueue) Put(types.Message, int) error {
	if q.fail {
		return errors.New("injected enqueue failure")
	}
	q.puts++
	return nil
}

type admissionFailureQueue struct {
	testQueue
	held, calls, released int
}

func (q *admissionFailureQueue) TryPublication(message.FetcherRequest) (func(), bool, error) {
	q.calls++
	if q.calls == 2 {
		return nil, false, errors.New("injected admission failure")
	}
	q.held++
	return func() { q.held--; q.released++ }, true, nil
}
func testService(t *testing.T) *Service {
	t.Helper()
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	c := next.NewCore()
	for _, w := range []next.Work{
		{ID: 1, URL: "https://a.test/1", Origin: "https://a.test", Site: "a.test"},
		{ID: 2, URL: "https://b.test/2", Origin: "https://b.test", Site: "b.test"},
	} {
		if _, err := c.Add(w); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewRAMDiagnostic([]*next.Core{c}, p, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
func TestQueueInterfaceFallbackConsumesOnlyAcceptedWork(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{true: "failure", false: "success"}[fail], func(t *testing.T) {
			s := testService(t)
			q := &testQueue{fail: fail}
			p := &Publisher{Service: s, Output: q, Strategy: next.BreadthFirst, LocalLimit: 2, Batch: 2}
			_, err := p.OnMessageContext(context.Background(), types.Message{})
			if (err != nil) != fail {
				t.Fatal(err)
			}
			counts, err := s.Counts()
			if err != nil {
				t.Fatal(err)
			}
			want := int64(0)
			if fail {
				want = 2
			}
			if counts["pending_and_active"] != want {
				t.Fatal(counts)
			}
		})
	}
}
func TestAdmissionFailureReturnsEveryCreditWithoutConsumingWork(t *testing.T) {
	s := testService(t)
	q := &admissionFailureQueue{}
	p := &Publisher{Service: s, Output: q, Strategy: next.BreadthFirst, LocalLimit: 2, Batch: 2}
	if _, err := p.OnMessageContext(context.Background(), types.Message{}); err == nil {
		t.Fatal("expected failure")
	}
	if q.held != 0 || q.released != 1 || q.puts != 0 {
		t.Fatal(q)
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 2 {
		t.Fatal(counts, err)
	}
}
