package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

func TestDetectorReadFenceAllowsURLWriterAndBlocksChangedEvidence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, _ := NewManifest("pebble", strings.Repeat("e", 64), 1, 16<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	key := []byte("native/evidence-outbox/00000000000000000001")
	if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{key, []byte("1")}}}); err != nil {
		t.Fatal(err)
	}
	d, err := NewDetector(l, frontier.EvidenceAnalyzer{Repeated: repetition.Default()}, checkedPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	started, done := make(chan struct{}), make(chan error, 1)
	calls := 0
	err = d.readWithApply(ctx, func(tx *evidenceTransaction) error { var n int; return tx.Read(string(key), &n) }, func() error {
		calls++
		go func() {
			close(started)
			done <- checkedCommit(t, l, ctx, checkedOperation{ID: "change-read", Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[0], Mutations: []Mutation{{Record: Record{key, []byte("2")}}}}}})
		}()
		<-started
		if err := l.WithOwner(m.Owners[0], func(e Engine) error {
			return e.Commit(ctx, []Mutation{{Record: Record{[]byte("url-test"), []byte("durable")}}})
		}); err != nil {
			return err
		}
		select {
		case <-done:
			t.Error("evidence writer passed active logical read fence")
		default:
		}
		return ErrReadChanged // Callback errors must never retry a committed URL effect.
	})
	if !errors.Is(err, ErrReadChanged) || calls != 1 {
		t.Fatal("callback was retried", calls, err)
	}
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("evidence fence leaked")
	}
	if len(l.evidenceKeys) != 0 {
		t.Fatal("logical fences retained")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic missing")
			}
		}()
		_ = d.readWithApply(ctx, func(tx *evidenceTransaction) error { var n int; return tx.Read(string(key), &n) }, func() error { panic("controlled callback failure") })
	}()
	if len(l.evidenceKeys) != 0 {
		t.Fatal("panic retained logical fences")
	}
}
