package delivery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSequentialJournalRecoversPartialTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipeline.log")
	policy := testPolicy(t)
	h, err := OpenLog(path)
	must(t, err)
	q, err := h.Queue("one", 100, 3, policy)
	must(t, err)
	m := input(t, 1)
	must(t, q.Put(m, 0))
	must(t, q.Stop())
	before, err := os.ReadFile(path)
	must(t, err)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	must(t, err)
	_, err = f.Write([]byte{1, 2, 3})
	must(t, err)
	must(t, f.Close())
	h, err = OpenLog(path)
	must(t, err)
	q, err = h.Queue("one", 100, 3, policy)
	must(t, err)
	must(t, q.Start())
	got := take(t, q)
	if got.ID != m.ID {
		t.Fatal("lost committed record")
	}
	must(t, q.Stop())
	after, err := os.ReadFile(path)
	must(t, err)
	if len(after) != len(before) {
		t.Fatal("partial tail retained")
	}
	after[len(after)-1] ^= 1
	must(t, os.WriteFile(path, after, 0600))
	if h, err = OpenLog(path); err == nil {
		h.Close()
		t.Fatal("accepted corrupt committed frame")
	}
}
func TestSequentialJournalSyncFailureDoesNotAcknowledge(t *testing.T) {
	h, err := OpenLog(filepath.Join(t.TempDir(), "pipeline.log"))
	must(t, err)
	q, err := h.Queue("one", 100, 3, testPolicy(t))
	must(t, err)
	defer q.Stop()
	must(t, h.journal.file.Close())
	if err = q.Put(input(t, 1), 0); err == nil {
		t.Fatal("acknowledged failed journal write")
	}
	if q.Len() != 0 {
		t.Fatal("uncommitted delivery became visible")
	}
}
