package delivery

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/types"
	"path/filepath"
	"testing"
)

func TestAtomicTransferIsDurableAndConsumesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipeline.log")
	p := testPolicy(t)
	h, err := OpenLog(path)
	must(t, err)
	from, err := h.Queue("from", 100, 3, p)
	must(t, err)
	to, err := h.Queue("to", 100, 3, p)
	must(t, err)
	m := input(t, 1)
	a, b := input(t, 2), input(t, 3)
	must(t, from.Put(m, 0))
	must(t, from.Start())
	m = take(t, from)
	before := h.Commits()
	done, err := from.CommitDelivery(context.Background(), m, []types.Message{a, b}, to, 0)
	must(t, err)
	if !done {
		t.Fatal("native handoff declined")
	}
	if h.Commits() != before+1 {
		t.Fatal("handoff did not share one commit")
	}
	if !errors.Is(from.EndTransaction(m, true), ErrStale) {
		t.Fatal("input consumed twice")
	}
	must(t, from.Stop())
	must(t, to.Stop())
	h, err = OpenLog(path)
	must(t, err)
	from, err = h.Queue("from", 100, 3, p)
	must(t, err)
	to, err = h.Queue("to", 100, 3, p)
	must(t, err)
	defer from.Stop()
	defer to.Stop()
	if from.Len() != 0 || to.Len() != 2 {
		t.Fatal("lost atomic recovery state", from.Len(), to.Len())
	}
	must(t, to.Start())
	for _, want := range []string{a.ID, b.ID} {
		got := take(t, to)
		if got.ID != want {
			t.Fatal("changed output identities/order")
		}
		must(t, to.EndTransaction(got, true))
	}
}
func TestAtomicTransferFailureLeavesInputAndNoOutputs(t *testing.T) {
	h, err := OpenLog(filepath.Join(t.TempDir(), "pipeline.log"))
	must(t, err)
	p := testPolicy(t)
	from, err := h.Queue("from", 100, 3, p)
	must(t, err)
	to, err := h.Queue("to", 1, 3, p)
	must(t, err)
	defer from.Stop()
	defer to.Stop()
	must(t, from.Put(input(t, 1), 0))
	must(t, from.Start())
	m := take(t, from)
	done, err := from.CommitDelivery(context.Background(), m, []types.Message{input(t, 2), input(t, 3)}, to, 0)
	if done || !errors.Is(err, ErrFull) {
		t.Fatal(done, err)
	}
	if to.Len() != 0 {
		t.Fatal("partial output escaped failed transaction")
	}
	if _, saved, err := from.LoadOutputs(m); err != nil || saved {
		t.Fatal("failed transaction changed input", saved, err)
	}
	must(t, from.EndTransaction(m, false))
	retry := take(t, from)
	if retry.ID != m.ID {
		t.Fatal("input lost")
	}
	must(t, from.EndTransaction(retry, true))
}
