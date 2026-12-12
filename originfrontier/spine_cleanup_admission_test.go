package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestUnchangedFrameCleanupOnlySynchronizesFinalBarrier(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	for start := 0; start < 300; start += 100 {
		var work []Work
		for i := start; i < start+100; i++ {
			work = append(work, Work{URL: fmt.Sprintf("http://allowed.test/%d", i), Origin: "http://allowed.test", Site: "allowed.test"})
		}
		if _, err = s.Append(ctx, fmt.Sprint(start), work); err != nil {
			t.Fatal(err)
		}
	}
	before := s.syncCommits.Load()
	b := &SpinePageBackend{Store: s}
	var cursor int64
	total := 0
	for {
		next, n, deleted, rewritten, done, err := b.Cleanup(ctx, cursor, func(string) bool { return false }, true)
		if err != nil || n > 128 || deleted != 0 || rewritten != 0 || !done && next <= cursor {
			t.Fatal(next, n, deleted, rewritten, done, err)
		}
		total += n
		cursor = next
		if !done && s.syncCommits.Load() != before {
			t.Fatal("unchanged intermediate scan committed")
		}
		if done {
			break
		}
	}
	if total != 300 || s.syncCommits.Load() != before+1 {
		t.Fatal("missing final durability barrier", total, s.syncCommits.Load()-before)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	pending, completed, pages, origins := s.Counts()
	if pending != 300 || completed != 0 || pages != 3 || origins != 1 {
		t.Fatal("cleanup changed unrelated state", pending, completed, pages, origins)
	}
}

func TestFrameCleanupFinalBarrierFailureIsVisible(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Append(ctx, "initial", []Work{{URL: "http://allowed.test/", Origin: "http://allowed.test", Site: "allowed.test"}}); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("synthetic final Sync failure")
	s.commitBatch = func(*pebble.Batch) error { return failed }
	cursor, n, _, _, done, err := (&SpinePageBackend{Store: s}).Cleanup(ctx, 0, func(string) bool { return false }, true)
	if !errors.Is(err, failed) || cursor != 0 || n != 0 || done {
		t.Fatal("cleanup acknowledged failed final barrier", cursor, n, done, err)
	}
}

func TestFrameCleanupInspectionDoesNotOwnMutationMailbox(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Append(ctx, "initial", []Work{{URL: "http://allowed.test/", Origin: "http://allowed.test", Site: "allowed.test"}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		first := true
		_, _, _, _, _, err := (&SpinePageBackend{Store: s}).Cleanup(ctx, 0, func(string) bool {
			if first {
				first = false
				close(entered)
				<-release
			}
			return false
		}, true)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("inspection did not start")
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := s.Append(ctx, "unrelated", []Work{{URL: "http://other.test/", Origin: "http://other.test", Site: "other.test"}})
		wrote <- err
	}()
	blocked := false
	select {
	case err = <-wrote:
	case <-time.After(500 * time.Millisecond):
		blocked = true
	}
	close(release)
	if cleanupErr := <-done; cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	if blocked {
		err = <-wrote
	}
	if blocked || err != nil {
		t.Fatal("unrelated durable work waited for frame inspection", blocked, err)
	}
}
