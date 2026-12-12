package delivery

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func takeSharded(t *testing.T, q *ShardedQueue) types.Message {
	t.Helper()
	select {
	case m := <-q.GetChannel():
		return m
	case <-time.After(time.Second):
		t.Fatal("no sharded delivery")
		return types.Message{}
	}
}
func TestShardedJournalWorkerContractAndAtomicSameSite(t *testing.T) {
	hubs := make([]*Hub, 4)
	root := t.TempDir()
	for i := range hubs {
		var err error
		hubs[i], err = OpenLog(filepath.Join(root, string(rune('a'+i))+".log"))
		must(t, err)
	}
	p := testPolicy(t)
	from, err := Sharded(hubs, "from", 0, 3, p)
	must(t, err)
	to, err := Sharded(hubs, "to", 0, 3, p)
	must(t, err)
	defer from.Stop()
	defer to.Stop()
	m, err := types.NewMessage(message.FetcherRequest{URI: "http://fixture.test/a"}, types.FetcherRequestType)
	must(t, err)
	out, err := types.NewMessage(message.FetcherRequest{URI: "http://fixture.test/b"}, types.FetcherRequestType)
	must(t, err)
	must(t, from.Put(m, 0))
	must(t, from.Start())
	m = takeSharded(t, from)
	done, err := from.CommitDelivery(context.Background(), m, []types.Message{out}, to, 0)
	must(t, err)
	if !done {
		t.Fatal("same-site atomic delivery declined")
	}
	if from.Len() != 0 || to.Len() != 1 {
		t.Fatal("lost or duplicated transfer", from.Len(), to.Len())
	}
	must(t, to.Start())
	got := takeSharded(t, to)
	if got.ID != out.ID {
		t.Fatal("output identity changed")
	}
	must(t, to.SaveOutputs(got, nil))
	_, saved, err := to.LoadOutputs(got)
	must(t, err)
	if !saved {
		t.Fatal("empty committed outputs lost")
	}
	must(t, to.EndTransaction(got, true))
	if to.Len() != 0 {
		t.Fatal("completion did not release child")
	}
	var r message.FetcherRequest
	must(t, json.Unmarshal(got.Message, &r))
	if r.URI != "http://fixture.test/b" {
		t.Fatal(r.URI)
	}
}

func TestJournalPressureAgeSurvivesOutputSaveAndRestart(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pipeline.log")
	p := testPolicy(t)
	h, err := OpenLog(path)
	must(t, err)
	q, err := h.Queue("source", 0, 3, p)
	must(t, err)
	m := input(t, 99)
	must(t, q.Put(m, 0))
	must(t, q.Start())
	m = take(t, q)
	time.Sleep(25 * time.Millisecond)
	counts, before, err := q.Pressure()
	must(t, err)
	if counts["leased"] != 1 || before < .02 {
		t.Fatal(counts, before)
	}
	must(t, q.SaveOutputs(m, nil))
	_, after, err := q.Pressure()
	must(t, err)
	if after < before {
		t.Fatal("saved outputs reset queue age", before, after)
	}
	must(t, q.Stop())
	h, err = OpenLog(path)
	must(t, err)
	q, err = h.Queue("source", 0, 3, p)
	must(t, err)
	defer q.Stop()
	counts, recovered, err := q.Pressure()
	must(t, err)
	if counts["pending"] != 1 || recovered < after {
		t.Fatal("restart changed queue age", counts, recovered, after)
	}
}
