package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"math"
	"testing"
)

func TestContentCardinalityBoundedDuplicateAndCrossShardMerge(t *testing.T) {
	var a, b, all contentCardinality
	if a.estimate() != 0 {
		t.Fatal("empty estimate")
	}
	for i := 0; i < 100000; i++ {
		digest := fmt.Sprint(i)
		all.add(digest)
		if i%2 == 0 {
			a.add(digest)
		} else {
			b.add(digest)
		}
		a.add("shared")
		b.add("shared")
	}
	a.merge(b[:])
	all.add("shared")
	if a != all {
		t.Fatal("shard placement changes distinct-content estimate")
	}
	if error := math.Abs(float64(a.estimate())/100001 - 1); error > 0.03 {
		t.Fatal("unexpected estimation error", a.estimate(), error)
	}
	before := a.estimate()
	for i := 0; i < 100000; i++ {
		a.add(fmt.Sprint(i))
	}
	if a.estimate() != before {
		t.Fatal("duplicates increased cardinality")
	}
	clear(a[:])
	if a.estimate() != 0 {
		t.Fatal("purged estimate retained content")
	}
}

func TestNativeQueueReportsDistinctContentRatherThanFetchCount(t *testing.T) {
	_, policy, _ := originTestStore(t)
	q, err := NewReadyQueueRAM([]*Core{NewCore(), NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: HostDiverse, MaxPending: 16, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	requests := []message.FetcherRequest{{URI: "http://one.test/"}, {URI: "http://two.test/"}, {URI: "http://three.test/"}}
	if _, err = q.Discover(context.Background(), requests, false); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		input := readyGet(t, q)
		var request message.FetcherRequest
		if err = json.Unmarshal(input.Message, &request); err != nil {
			t.Fatal(err)
		}
		digest := "same"
		if i == 2 {
			digest = "other"
		}
		out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: request, Success: true, HTTPCode: 200, ContentMD5: digest, Header: map[string][]string{"Content-Type": {"text/html"}}}, types.FetcherResponseType)
		if err != nil {
			t.Fatal(err)
		}
		if err = q.SaveOutputs(input, []types.Message{out}); err != nil {
			t.Fatal(err)
		}
		if err = q.SaveOutputs(input, []types.Message{out}); err != nil {
			t.Fatal(err)
		}
		if err = q.EndTransaction(input, true); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["unique_html"] != 2 || counts["unique_html_estimated"] != 1 || counts["terminal_outcomes"] != 3 {
		t.Fatal(counts, err)
	}
}
