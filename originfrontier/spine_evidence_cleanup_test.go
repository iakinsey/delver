package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
)

func TestNativeCompactCleanupFinalWriteFenceAndDeletion(t *testing.T) {
	for _, target := range []string{"https://retained.test/", "https://other-policy-change.test/"} {
		t.Run(target, func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			s, err := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			key := []byte("trap/gateway/retained.test")
			before := s.syncCommits.Load()
			err = s.submitCompactCleanup(ctx, func(*spineView) ([]codec.Mutation, error) {
				if _, err := policy.Trigger(target, "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
					return nil, err
				}
				return []codec.Mutation{{Record: codec.Record{Key: key, Value: []byte(`{"uri":"https://retained.test/"}`)}}}, nil
			})
			if !errors.Is(err, protection.ErrChanged) && !errors.Is(err, protection.ErrBlocked) {
				t.Fatal("late quarantine did not reject replacement", err)
			}
			if s.syncCommits.Load() != before || s.failure.Load() != nil {
				t.Fatal("rejected cleanup committed or poisoned owner")
			}
			view, err := s.acquireView()
			if err != nil {
				t.Fatal(err)
			}
			_, err = (spineEvidenceReader{store: s, view: view}).Get(ctx, key)
			view.reader.release()
			if !errors.Is(err, codec.ErrNotFound) {
				t.Fatal("cleanup resurrected retained destination", err)
			}
			// A fresh delete must be admitted even if the key itself names a
			// quarantined site. It cannot recreate any protected reference.
			if err := s.submitCompactCleanup(ctx, func(*spineView) ([]codec.Mutation, error) {
				return []codec.Mutation{{Record: codec.Record{Key: key}, Delete: true}}, nil
			}); err != nil {
				t.Fatal("protection prevented deletion", err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			before = s.syncCommits.Load()
			err = s.submitCompactCleanup(cancelled, func(*spineView) ([]codec.Mutation, error) {
				cancel()
				return []codec.Mutation{{Record: codec.Record{Key: []byte("repeated/site/allowed.test")}, Delete: true}}, nil
			})
			if !errors.Is(err, context.Canceled) || s.syncCommits.Load() != before || s.failure.Load() != nil {
				t.Fatal("cancelled preparation committed or poisoned owner", err)
			}
		})
	}
}

func TestNativeCompactDetectorRemovalPreservesOwnerAndRestarts(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint(afterCommit), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			if _, err := s.AppendUniform(ctx, "unrelated", []Work{{URL: "https://unrelated.test/", Origin: "https://unrelated.test", Site: "unrelated.test"}}); err != nil {
				t.Fatal(err)
			}
			var seed []codec.Mutation
			for i := 0; i < 140; i++ {
				seed = append(seed, codec.Mutation{Record: codec.Record{Key: []byte(fmt.Sprintf("repeated/site/%03d.test", i)), Value: []byte(`{"uri":"https://blocked.test/"}`)}}, codec.Mutation{Record: codec.Record{Key: []byte(fmt.Sprintf("native/repeated-host-routing/%03d.test", i)), Value: []byte(`"repeated"`)}})
			}
			seed = append(seed, codec.Mutation{Record: codec.Record{Key: []byte("repeated/site/unrelated.test"), Value: []byte(`{"uri":"https://unrelated.test/"}`)}})
			for start := 0; start < len(seed); start += 128 {
				rows := seed[start:min(start+128, len(seed))]
				if err := s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error { return s.applyCompactCleanup(view, batch, rows) }}).err; err != nil {
					t.Fatal(err)
				}
			}
			match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
			var cursor codec.CompactDetectorCursor
			for {
				pass, err := s.cleanCompactDetectorPass(ctx, cursor, match, false)
				if err != nil {
					t.Fatal(err)
				}
				cursor = pass.Cursor
				if pass.Scanned > 0 {
					break
				}
				if pass.Complete {
					t.Fatal("fixture never reached matched metadata")
				}
			}
			failure := errors.New("controlled ordinary metadata sync failure")
			s.commitBatch = func(batch *pebble.Batch) error {
				if afterCommit {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			pass, err := s.cleanCompactDetectorPass(ctx, cursor, match, false)
			if !errors.Is(err, failure) || pass.Scanned != 0 || len(pass.Mutations) != 0 || len(pass.Cursor.After) != 0 {
				t.Fatal("failure advanced cleanup cursor", pass, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			for {
				pass, err := s.cleanCompactDetectorPass(ctx, cursor, match, false)
				if err != nil || pass.Scanned > 64 || len(pass.Mutations) > 128 {
					t.Fatal("bounded recovery failed", err)
				}
				cursor = pass.Cursor
				if pass.Complete {
					break
				}
			}
			before := s.syncCommits.Load()
			cursor = codec.CompactDetectorCursor{}
			for {
				pass, err := s.cleanCompactDetectorPass(ctx, cursor, match, true)
				if err != nil {
					t.Fatal(err)
				}
				cursor = pass.Cursor
				if pass.Complete {
					break
				}
			}
			if s.syncCommits.Load() != before {
				t.Fatal("verification wrote cleanup state")
			}
			view, err := s.acquireView()
			if err != nil {
				t.Fatal(err)
			}
			defer view.reader.release()
			reader := spineEvidenceReader{store: s, view: view}
			if _, err := reader.Get(ctx, []byte("repeated/site/unrelated.test")); err != nil {
				t.Fatal("unrelated metadata lost", err)
			}
			rows, err := reader.Scan(ctx, []byte("native/repeated-host-routing/"), nil, 1)
			if err != nil || len(rows) != 0 {
				t.Fatal("routing records survived", err)
			}
			if pending, _, _, _ := s.Counts(); pending != 1 {
				t.Fatal("ordinary cleanup lost unrelated pending work", pending)
			}
		})
	}
}

func TestNativeCompactDetectorRejectsLegacyEvidenceBeforeMutation(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
		if err := preparedURLSet(view, batch, spineEvidenceKey([]byte("repeated/site/legacy.test")), []byte(`{"uri":"https://legacy.test/"}`)); err != nil {
			return err
		}
		return batch.Set([]byte("format"), []byte("resident-spine-12"), nil)
	}}).err; err != nil {
		t.Fatal(err)
	}
	before := s.syncCommits.Load()
	if pass, err := s.cleanCompactDetectorPass(ctx, codec.CompactDetectorCursor{}, func(string) bool { return true }, false); !errors.Is(err, errCompactEvidenceUpgrade) || len(pass.Mutations) > 0 {
		t.Fatal("legacy evidence silently adopted", err)
	}
	if _, err := s.beginCompactFamilyRemoval(ctx, "repeated/family/legacy", "", nil); !errors.Is(err, errCompactEvidenceUpgrade) {
		t.Fatal("legacy family mutation allowed", err)
	}
	if s.syncCommits.Load() != before || s.failure.Load() != nil {
		t.Fatal("version rejection wrote or poisoned owner")
	}
	if _, err := s.AppendUniform(ctx, "unrelated", []Work{{URL: "https://unrelated.test/", Origin: "https://unrelated.test", Site: "unrelated.test"}}); err != nil {
		t.Fatal("legacy evidence rejection blocked unrelated work", err)
	}
}

func TestNativeCompactFamilyRemovalRecoversCommitBoundaries(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint(afterCommit), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			if _, err := s.AppendUniform(ctx, "existing", []Work{{URL: "https://unrelated.test/", Origin: "https://unrelated.test", Site: "unrelated.test"}}); err != nil {
				t.Fatal(err)
			}
			key := "repeated/family/selected"
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
			prefix := []byte("family/" + hash + "/")
			directory, _ := json.Marshal(key)
			seed := []codec.Mutation{{Record: codec.Record{Key: []byte("native/family-directory/" + hash), Value: directory}}, {Record: codec.Record{Key: append(bytes.Clone(prefix), []byte("head")...), Value: []byte(`{"fields":{},"digest":"fixture-generation"}`)}}, {Record: codec.Record{Key: []byte("repeated/site/unrelated.test"), Value: []byte(`{"site":"unrelated.test"}`)}}}
			for i := 0; i < 300; i++ {
				seed = append(seed, codec.Mutation{Record: codec.Record{Key: []byte(fmt.Sprintf("%spart/%04d", prefix, i)), Value: []byte("synthetic metadata")}})
			}
			for i := 0; i < 20; i++ {
				seed = append(seed, codec.Mutation{Record: codec.Record{Key: []byte(fmt.Sprintf("native/family-retired/%s/%04d", hash, i)), Value: []byte("synthetic retired metadata")}})
			}
			for i := 0; i < 20; i++ {
				seed = append(seed, codec.Mutation{Record: codec.Record{Key: []byte(fmt.Sprintf("repeated/member/selected/member-%d.test", i)), Value: []byte("1")}})
			}
			for start := 0; start < len(seed); start += 128 {
				rows := seed[start:min(start+128, len(seed))]
				if err := s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error { return s.applyCompactCleanup(view, batch, rows) }}).err; err != nil {
					t.Fatal(err)
				}
			}
			job, err := s.beginCompactFamilyRemoval(ctx, key, "fixture-generation", nil)
			if err != nil {
				t.Fatal(err)
			}
			// Reconstructing this family's heads is rejected; the owner itself
			// remains healthy and can serve unrelated work between bounded passes.
			err = s.submit(ctx, spineRequest{apply: func(view *spineView, _ *pebble.Batch) error {
				return s.checkCompactFamilyCleanup(view, []codec.Mutation{{Record: codec.Record{Key: append(bytes.Clone(prefix), []byte("head")...), Value: []byte("replacement")}}})
			}}).err
			if !errors.Is(err, errCompactFamilyCleanupPending) || s.failure.Load() != nil {
				t.Fatal("target fence failed or paused owner", err)
			}
			n, complete, err := s.removeCompactFamilyPass(ctx, job)
			if err != nil || n != 127 || complete {
				t.Fatal("first pass was not bounded", n, complete, err)
			}
			failure := errors.New("controlled cleanup commit boundary failure")
			s.commitBatch = func(batch *pebble.Batch) error {
				if afterCommit {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			if _, _, err := s.removeCompactFamilyPass(ctx, job); !errors.Is(err, failure) {
				t.Fatal("cleanup fault missed", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			before := s.syncCommits.Load()
			again, err := s.beginCompactFamilyRemoval(ctx, key, "fixture-generation", nil)
			if err != nil || !bytes.Equal(again, job) || s.syncCommits.Load() != before {
				t.Fatal("restart replaced target or added a commit", err)
			}
			for passes := 0; ; passes++ {
				if passes > 10 {
					t.Fatal("cleanup failed to finish")
				}
				n, done, err := s.removeCompactFamilyPass(ctx, job)
				if err != nil || n > 127 {
					t.Fatal("cleanup recovery failed", n, err)
				}
				if done {
					break
				}
			}
			view, err := s.acquireView()
			if err != nil {
				t.Fatal(err)
			}
			defer view.reader.release()
			reader := spineEvidenceReader{store: s, view: view}
			for _, p := range [][]byte{prefix, []byte("native/family-retired/" + hash + "/"), []byte("repeated/member/selected/")} {
				rows, err := reader.Scan(ctx, p, nil, 1)
				if err != nil || len(rows) != 0 {
					t.Fatal("target metadata remained", string(p), err)
				}
			}
			if _, err := reader.Get(ctx, job); !errors.Is(err, codec.ErrNotFound) {
				t.Fatal("cleanup target remained", err)
			}
			if _, err := reader.Get(ctx, []byte("repeated/site/unrelated.test")); err != nil {
				t.Fatal("unrelated metadata lost", err)
			}
			if pending, _, _, _ := s.Counts(); pending != 1 {
				t.Fatal("cleanup lost pending URL", pending)
			}
			before = s.syncCommits.Load()
			if _, done, err := s.removeCompactFamilyPass(ctx, job); err != nil || !done || s.syncCommits.Load() != before {
				t.Fatal("completed target was not idempotent", err)
			}
			fresh := []codec.Mutation{{Record: codec.Record{Key: []byte("native/family-directory/" + hash), Value: directory}}, {Record: codec.Record{Key: append(bytes.Clone(prefix), []byte("head")...), Value: []byte(`{"fields":{},"digest":"new-generation"}`)}}}
			if err := s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error { return s.applyCompactCleanup(view, batch, fresh) }}).err; err != nil {
				t.Fatal(err)
			}
			before = s.syncCommits.Load()
			if _, err := s.beginCompactFamilyRemoval(ctx, key, "fixture-generation", nil); !errors.Is(err, codec.ErrReadChanged) || s.syncCommits.Load() != before || s.failure.Load() != nil {
				t.Fatal("stale cleanup target removed new family generation", err)
			}
		})
	}
}
