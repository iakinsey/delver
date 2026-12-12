package protection

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUnchangedDestinationDigestDoesNotAwaitProgressWriter(t *testing.T) {
	p := fixturePolicy(t)
	want := p.DestinationDigest()
	p.mu.Lock()
	result := make(chan string, 1)
	go func() { result <- p.DestinationDigest() }()
	select {
	case got := <-result:
		p.mu.Unlock()
		if got != want {
			t.Fatal("unchanged policy digest changed")
		}
	case <-time.After(100 * time.Millisecond):
		p.mu.Unlock()
		<-result
		t.Fatal("cached destination digest waited behind progress writer")
	}
}

func TestDestinationDigestFastReadDoesNotHideNewQuarantine(t *testing.T) {
	p := fixturePolicy(t)
	before := p.DestinationDigest()
	victim := "http://synthetic-blocked.test/"
	if _, err := p.Trigger(victim, "synthetic", "crawl", "run", 0); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	after := p.DestinationDigest()
	if after == before {
		t.Fatal("published quarantine left old digest readable")
	}
	if err := p.GuardDestinationDigest(before, func() error { t.Fatal("stale certificate authorized publication"); return nil }); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
	if err := p.Check(victim); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	ctx, cancel, err := p.Begin(context.Background(), victim)
	if cancel != nil {
		cancel()
	}
	_ = ctx
	if !errors.Is(err, ErrBlocked) {
		t.Fatal("blocked request admitted", err)
	}
}

func TestDestinationDigestMemoIsBoundToPublishedIndex(t *testing.T) {
	p := fixturePolicy(t)
	want := p.DestinationDigest()
	// Recovery-copy accounting can prepare a digest while a policy writer
	// still holds mu, before its replacement enforcement index is published.
	p.mu.Lock()
	p.recoveryDigest.Store("unpublished-generation")
	result := make(chan string, 1)
	go func() { result <- p.DestinationDigest() }()
	select {
	case got := <-result:
		p.recoveryDigest.Store(want)
		p.mu.Unlock()
		if got != want {
			t.Fatal("unpublished recovery state escaped as destination policy", got)
		}
	case <-time.After(100 * time.Millisecond):
		p.recoveryDigest.Store(want)
		p.mu.Unlock()
		<-result
		t.Fatal("published-policy memo waited behind writer")
	}
}
