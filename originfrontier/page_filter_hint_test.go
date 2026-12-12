package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func TestHistoricalDiscoveryDoesNotAwaitAdvisoryHint(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	uri := "https://fixture.test/visited"
	if _, err := s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "visit", Edges: []report.URL{{URI: uri}}, Visited: []string{uri}}); err != nil {
		t.Fatal(err)
	}
	// Hold only the advisory acknowledgment, as when the ready owner is busy
	// completing an unrelated durable operation. The authoritative read is real.
	o := &readyOwner{commands: make(chan readyCommand, 32), done: make(chan struct{})}
	q := &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Policy: policy}, owners: []*readyOwner{o}}, backends: []pageBackend{&SpinePageBackend{Store: s}}}
	q.nativeURLAccounting.Store(true)
	release, held, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		cmd := <-o.commands
		cmd.reply <- readyAnswer{puts: cmd.puts}
		cmd = <-o.commands
		close(held)
		<-release
		cmd.reply <- readyAnswer{}
	}()
	defer func() { close(release); <-joined }()
	result := make(chan readyAnswer, 1)
	go func() {
		result <- q.filterPageDiscoveries(ctx, 0, []readyCommand{{work: Work{URL: uri}}})
	}()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("historical hit did not reach advisory hint")
	}
	select {
	case got := <-result:
		if got.err != nil || len(got.puts) != 0 {
			t.Fatal("historical decision changed", got)
		}
	case <-time.After(time.Second):
		t.Fatal("authoritative historical decision waited for an optional RAM hint")
	}
}

func TestHistoricalWarmSkipsFullMailbox(t *testing.T) {
	_, policy, _ := originTestStore(t)
	o := &readyOwner{commands: make(chan readyCommand, 1), done: make(chan struct{})}
	o.commands <- readyCommand{kind: "existing"}
	q := &ReadyQueue{options: ReadyQueueOptions{Policy: policy}, owners: []*readyOwner{o}}
	finished := make(chan error, 1)
	go func() {
		finished <- q.warmHistoricalVisits(context.Background(), []string{"https://fixture.test/visited"})
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		// Release a mistakenly blocking implementation so the test leaks no caller.
		<-o.commands
		<-finished
		t.Fatal("optional warm waited for a full owner mailbox")
	}
	if cmd := <-o.commands; cmd.kind != "existing" {
		t.Fatal("warming replaced authoritative queued work", cmd.kind)
	}
}

func TestHistoricalWarmRechecksProtectionInOwner(t *testing.T) {
	_, policy, _ := originTestStore(t)
	o := &readyOwner{policy: policy, commands: make(chan readyCommand, 32), done: make(chan struct{})}
	q := &ReadyQueue{options: ReadyQueueOptions{Policy: policy}, owners: []*readyOwner{o}}
	uri := "https://fixture.test/visited"
	if err := q.warmHistoricalVisits(context.Background(), []string{uri}); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Trigger(uri, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	c := NewCore()
	go o.run(c, BreadthFirst, 32, 3, false)
	defer o.call(context.Background(), readyCommand{kind: "stop"})
	answer := o.call(context.Background(), readyCommand{kind: "filter", puts: []readyCommand{{work: Work{URL: uri, Site: "fixture.test", Origin: "https://fixture.test"}}}})
	if answer.err != nil || len(answer.puts) != 1 {
		t.Fatal("a queued warm recreated a blocked historical hint", answer)
	}
}
