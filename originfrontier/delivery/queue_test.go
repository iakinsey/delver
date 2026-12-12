package delivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func testPolicy(t *testing.T) *protection.Policy {
	t.Helper()
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func input(t *testing.T, n int) types.Message {
	t.Helper()
	m, err := types.NewMessage(message.FetcherRequest{URI: fmt.Sprintf("http://fixture.test/%d", n)}, types.FetcherRequestType)
	must(t, err)
	return m
}
func take(t *testing.T, q *Queue) types.Message {
	t.Helper()
	select {
	case m := <-q.GetChannel():
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("delivery deadline")
		return types.Message{}
	}
}
func TestDurableDeliveryOutputsAndReplay(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { durableReplay(t, Open) })
	t.Run("sequential", func(t *testing.T) { durableReplay(t, OpenLog) })
}
func durableReplay(t *testing.T, open func(string) (*Hub, error)) {
	path := filepath.Join(t.TempDir(), "pipeline.sqlite")
	policy := testPolicy(t)
	h, err := open(path)
	must(t, err)
	q, err := h.Queue("one", 1024, 3, policy)
	must(t, err)
	a, b := input(t, 1), input(t, 2)
	must(t, q.Put(a, 0))
	must(t, q.Put(b, 1))
	must(t, q.Start())
	first := take(t, q)
	if first.ID != a.ID {
		t.Fatal("priority/identity changed")
	}
	out := input(t, 3)
	must(t, q.SaveOutputs(first, []types.Message{out}))
	must(t, q.Stop())
	h, err = open(path)
	must(t, err)
	q, err = h.Queue("one", 1024, 3, policy)
	must(t, err)
	defer q.Stop()
	must(t, q.Start())
	again := take(t, q)
	if again.ID != a.ID || again.DeliveryID == first.DeliveryID {
		t.Fatal("bad recovery ownership")
	}
	outputs, saved, err := q.LoadOutputs(again)
	must(t, err)
	if !saved || len(outputs) != 1 || outputs[0].ID != out.ID {
		t.Fatal("lost durable outputs")
	}
	if !errors.Is(q.EndTransaction(first, true), ErrStale) {
		t.Fatal("stale owner accepted")
	}
	must(t, q.EndTransaction(again, true))
	must(t, q.Put(a, 0))
	next := take(t, q)
	if next.ID != b.ID {
		t.Fatal("receipt replay recreated completed delivery")
	}
	must(t, q.EndTransaction(next, true))
}
func TestConcurrentJournalWritesWaitForCommit(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "pipeline.sqlite"))
	must(t, err)
	q, err := h.Queue("one", 1000, 3, testPolicy(t))
	must(t, err)
	defer q.Stop()
	entered, release := make(chan struct{}), make(chan struct{})
	blocked := make(chan error, 1)
	go func() {
		blocked <- h.update(context.Background(), func(tx *sql.Tx) (func(), error) {
			close(entered)
			<-release
			_, err := tx.Exec("SELECT 1")
			return nil, err
		})
	}()
	<-entered
	done := make(chan error, 64)
	for i := 0; i < 64; i++ {
		m := input(t, i)
		go func() { done <- q.Put(m, 0) }()
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(h.in) < 64 {
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("writers did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-done:
		close(release)
		t.Fatalf("ack before commit: %v", err)
	default:
	}
	close(release)
	must(t, <-blocked)
	for i := 0; i < 64; i++ {
		must(t, <-done)
	}
	c, err := q.Counts()
	must(t, err)
	if c["pending"] != 64 {
		t.Fatal(c)
	}
	if h.Commits() > 3 {
		t.Fatalf("waiting writers not grouped: %d commits", h.Commits())
	}
}
func TestConcurrentDuplicateAckAndRetry(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "pipeline.sqlite"))
	must(t, err)
	q, err := h.Queue("one", 100, 3, testPolicy(t))
	must(t, err)
	defer q.Stop()
	m := input(t, 1)
	must(t, q.Put(m, 0))
	must(t, q.Start())
	m = take(t, q)
	var wg sync.WaitGroup
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); done <- q.EndTransaction(m, false) }()
	}
	wg.Wait()
	close(done)
	success, stale := 0, 0
	for err := range done {
		if err == nil {
			success++
		} else if errors.Is(err, ErrStale) {
			stale++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || stale != 1 {
		t.Fatal(success, stale)
	}
	retry := take(t, q)
	if retry.Attempts != 1 {
		t.Fatal("duplicate retry increment", retry.Attempts)
	}
	must(t, q.EndTransaction(retry, true))
}
func TestClaimPassesLeasedPrefix(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "pipeline.sqlite"))
	must(t, err)
	q, err := h.Queue("one", 1000, 3, testPolicy(t))
	must(t, err)
	defer q.Stop()
	for i := 0; i < 150; i++ {
		must(t, q.Put(input(t, i), 0))
	}
	for i := 0; i < 150; i++ {
		m, err := q.claim()
		must(t, err)
		if m.ID == "" {
			t.Fatalf("leased prefix hid pending item %d", i)
		}
	}
	counts, err := q.Counts()
	must(t, err)
	if counts["leased"] != 150 || counts["pending"] != 0 {
		t.Fatal(counts)
	}
}
