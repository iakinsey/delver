package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
)

func TestRepeatedDirectoryIsCommittedImmutableAndRebuilt(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "shard")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	before, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if before != nil {
			before.reader.release()
		}
	}()
	key := append(append([]byte(nil), repeatedBandDirectory...), []byte("00/family")...)
	write := func(value []byte) error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
			return preparedURLSet(v, b, spineEvidenceKey(key), value)
		}}).err
	}
	if err := write([]byte("true")); err != nil {
		t.Fatal(err)
	}
	if s.commitDetails.count.Load() != 1 || s.commitDetails.total.Load() <= 0 {
		t.Fatal("durable owner commit did not expose engine timing")
	}
	oldReader := spineEvidenceReader{store: s, view: before}
	if _, err := oldReader.Get(ctx, key); !errors.Is(err, codec.ErrNotFound) {
		t.Fatal("old pinned view changed", err)
	}
	current, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	reader := spineEvidenceReader{store: s, view: current}
	rows, err := reader.Scan(ctx, repeatedBandDirectory, nil, 128)
	if err != nil || len(rows) != 1 || string(rows[0].Value) != "true" {
		t.Fatal("committed directory not published", rows, err)
	}
	rows[0].Value[0] = '!'
	if raw, err := reader.Get(ctx, key); err != nil || string(raw) != "true" {
		t.Fatal("caller mutated resident directory", string(raw), err)
	}
	if err := write(nil); err != nil {
		t.Fatal(err)
	}
	if raw, err := reader.Get(ctx, key); err != nil || string(raw) != "true" {
		t.Fatal("deletion changed older snapshot", err)
	}
	current.reader.release()
	// Close waits for pinned readers; release the old snapshot first.
	before.reader.release()
	before = nil
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	if view.repeatedLookup == nil {
		t.Fatal("bounded directory not rebuilt")
	}
	if _, err := (spineEvidenceReader{store: s, view: view}).Get(ctx, key); !errors.Is(err, codec.ErrNotFound) {
		t.Fatal("deleted directory entry resurrected", err)
	}
}

func TestRepeatedDirectoryOverflowUsesCompleteStorageFallback(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "shard"), "owner", allTestBuckets(), 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		for i := 0; i < 400; i++ {
			key := []byte(fmt.Sprintf("native/repeated-event-band/%04d/family", i))
			if err := preparedURLSet(v, b, spineEvidenceKey(key), []byte("true")); err != nil {
				return err
			}
		}
		return nil
	}}).err; err != nil {
		t.Fatal(err)
	}
	v, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	defer v.reader.release()
	if v.repeatedLookup != nil {
		t.Fatal("resident directory exceeded assigned budget")
	}
	reader := spineEvidenceReader{store: s, view: v}
	var after []byte
	count := 0
	for {
		rows, err := reader.Scan(ctx, repeatedBandDirectory, after, 128)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		count += len(rows)
		after = rows[len(rows)-1].Key
	}
	if count != 400 {
		t.Fatal("partial resident directory hid stored candidates", count)
	}
}

func TestRepeatedDirectoryDoesNotPublishFailedCommit(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "shard"), "owner", allTestBuckets(), 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before := s.view.Load().repeatedLookup
	injected := errors.New("injected sync failure")
	s.commitBatch = func(*pebble.Batch) error { return injected }
	key := []byte("native/repeated-event-band/00/uncommitted")
	err = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		if err := preparedURLSet(v, b, spineEvidenceKey(key), []byte("true")); err != nil {
			return err
		}
		if v.repeatedLookup == before {
			t.Error("candidate did not receive its own immutable directory")
		}
		return nil
	}}).err
	if !errors.Is(err, injected) || s.view.Load().repeatedLookup != before {
		t.Fatal("failed commit published a resident candidate", err)
	}
	if s.commitDetails.count.Load() != 0 {
		t.Fatal("pre-engine failure was counted as an engine commit")
	}
	if _, ok := before.records.Get(key); ok {
		t.Fatal("failed preparation mutated prior committed tree")
	}
}
