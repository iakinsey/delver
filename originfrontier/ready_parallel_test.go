package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestParallelDiscoveryWaitsForAllShardsAndDoesNotHideStorageFailureAsBlock(t *testing.T) {
	first, policy, _ := originTestStore(t)
	second, err := OpenOriginStore(context.Background(), filepath.Join(t.TempDir(), "second.sqlite"), "second-owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	q, err := NewReadyQueueRAM([]*Core{NewCore(), NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: HostDiverse, MaxPending: 16, Policy: policy, Stores: []originLedger{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer func() { unblock(); q.Close() }()
	for _, owner := range q.owners {
		reply := make(chan readyAnswer)
		owner.commands <- readyCommand{kind: "stats", reply: reply}
		go func() { <-release; <-reply }()
	}
	until := time.Now().Add(time.Second)
	for len(q.owners[0].commands) > 0 || len(q.owners[1].commands) > 0 {
		if time.Now().After(until) {
			t.Fatal("owner did not reach barrier")
		}
		runtime.Gosched()
	}
	uris := make([]string, 2)
	for _, site := range []string{"a.test", "b.test", "c.test", "d.test"} {
		uris[readyBucket(site, 2)] = "http://" + site + "/"
	}
	if uris[0] == "" || uris[1] == "" {
		t.Fatal("fixture did not cover independent shards")
	}
	finished := make(chan error, 1)
	go func() {
		_, err := q.Discover(context.Background(), []message.FetcherRequest{{URI: uris[0]}, {URI: uris[1]}}, false)
		finished <- err
	}()
	until = time.Now().Add(time.Second)
	for len(q.owners[0].commands) == 0 || len(q.owners[1].commands) == 0 {
		if time.Now().After(until) {
			t.Fatal("one blocked shard serialized the other shard")
		}
		runtime.Gosched()
	}
	_, err = policy.Trigger(uris[0], "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = second.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		t.Fatal("returned before accepted shard operations finished", err)
	default:
	}
	unblock()
	select {
	case err := <-finished:
		if !errors.Is(err, ErrClosed) || !errors.Is(err, protection.ErrChanged) || errors.Is(err, protection.ErrBlocked) {
			t.Fatal("storage failure may be suppressed as a blocked parent", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shard completion did not settle")
	}
}
