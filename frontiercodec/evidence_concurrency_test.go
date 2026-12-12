package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type selectiveEvidenceGate struct {
	Engine
	entered chan struct{}
	release chan struct{}
}

func (e *selectiveEvidenceGate) Commit(ctx context.Context, rows []Mutation) error {
	for _, row := range rows {
		if string(row.Key) == "repeated/page/isolated" && !row.Delete {
			select {
			case e.entered <- struct{}{}:
			default:
			}
			<-e.release
			break
		}
	}
	return e.Engine.Commit(ctx, rows)
}
func (e *selectiveEvidenceGate) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

func TestIndependentEvidenceDoesNotOwnURLWriterAndFencesMaintenance(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 1, 32<<20)
			m.DetectorFormat = 2
			lab, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer lab.Close()
			if err = lab.EnableConcurrentEvidence(); err != nil {
				t.Fatal(err)
			}
			original := lab.shards[0].engine
			gate := &selectiveEvidenceGate{Engine: original, entered: make(chan struct{}, 1), release: make(chan struct{})}
			lab.shards[0].engine = gate
			op := checkedOperation{ID: "independent-evidence", Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[0], Mutations: []Mutation{{Record: Record{[]byte("repeated/page/isolated"), []byte("synthetic metadata")}}}}}}
			complete := make(chan error, 1)
			go func() { complete <- lab.commitCheckedOperation(ctx, op, checkedPolicy(t)) }()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				close(gate.release)
				<-complete
				t.Fatal("metadata commit did not start")
			}
			adminEntered := make(chan struct{})
			adminDone := make(chan error, 1)
			go func() {
				adminDone <- lab.WithOwner(m.Owners[0], func(e Engine) error {
					close(adminEntered)
					return e.Commit(ctx, []Mutation{{Record: Record{Key: []byte("repeated/page/isolated")}, Delete: true}})
				})
			}()
			urlDone := make(chan error, 1)
			go func() {
				urlDone <- lab.WithURLMutation(m.Owners[0], func(e Engine) error {
					return e.Commit(ctx, []Mutation{{Record: Record{[]byte("url/unrelated-sentinel"), []byte("metadata")}}})
				})
			}()
			select {
			case err = <-urlDone:
				if err != nil {
					close(gate.release)
					<-complete
					<-adminDone
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				close(gate.release)
				<-complete
				<-adminDone
				<-urlDone
				t.Fatal("unrelated URL writer blocked behind evidence")
			}
			select {
			case <-adminEntered:
				close(gate.release)
				<-complete
				<-adminDone
				t.Fatal("cleanup crossed unfinished metadata commit")
			default:
			}
			close(gate.release)
			if err = <-complete; err != nil {
				t.Fatal(err)
			}
			if err = <-adminDone; err != nil {
				t.Fatal(err)
			}
			if _, err = original.Get(ctx, []byte("repeated/page/isolated")); err != ErrNotFound {
				t.Fatal("maintenance deletion was resurrected", err)
			}
			if err = lab.WithURLMutation(m.Owners[0], func(e Engine) error {
				return e.Commit(ctx, []Mutation{{Record: Record{[]byte("trap/blocked/bypass"), []byte("invalid")}}})
			}); err == nil {
				t.Fatal("unguarded metadata write accepted")
			}
		})
	}
}

func TestEvidenceIDCacheSharesDurableAllocationWithURLIDs(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			root := filepath.Join(t.TempDir(), "db")
			m, _ := NewManifest("badger", strings.Repeat("b", 64), shards, 64<<20)
			m.DetectorFormat = 2
			lab, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { lab.Close() }()
			if err = lab.EnableConcurrentEvidence(); err != nil {
				t.Fatal(err)
			}
			ids := make(chan int64, 512)
			failures := make(chan error, 16)
			var wait sync.WaitGroup
			for worker := 0; worker < 8; worker++ {
				wait.Add(1)
				go func(worker int) {
					defer wait.Done()
					for i := 0; i < 64; i++ {
						id, e := lab.takeMetadataID(ctx, fmt.Sprintf("https://same.example.test/source/%d/%d", worker, i))
						if e != nil {
							failures <- e
							return
						}
						ids <- id
					}
				}(worker)
			}
			wait.Add(1)
			go func() {
				defer wait.Done()
				var refs []IdentityRef
				for i := 0; i < 64; i++ {
					refs = append(refs, IdentityRef{URI: fmt.Sprintf("https://same.example.test/url/%d", i), Origin: "https://same.example.test", Site: "example.test"})
				}
				rows, e := lab.InternReferences(ctx, refs)
				if e != nil {
					failures <- e
					return
				}
				for _, row := range rows {
					ids <- row.ID
				}
			}()
			// Drain while producers run; the complete cohort is intentionally bounded.
			go func() { wait.Wait(); close(ids); close(failures) }()
			seen := map[int64]bool{}
			for id := range ids {
				if id < int64(NewIDBase) || seen[id] {
					t.Fatal("allocation collision", id)
				}
				seen[id] = true
			}
			for e := range failures {
				t.Fatal(e)
			}
			if len(seen) != 576 {
				t.Fatal("missing identities", len(seen))
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err = lab.takeMetadataID(canceled, "https://same.example.test/canceled"); !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation ignored", err)
			}
			if err = lab.Close(); err != nil {
				t.Fatal(err)
			}
			lab, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err = lab.EnableConcurrentEvidence(); err != nil {
				t.Fatal(err)
			}
			id, err := lab.takeMetadataID(ctx, "https://same.example.test/restart")
			if err != nil || seen[id] {
				t.Fatal("ID reused after restart", id, err)
			}
		})
	}
}
