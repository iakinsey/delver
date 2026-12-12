package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type reverseFrameCancellation struct {
	Engine
	cancel context.CancelFunc
	fired  *atomic.Bool
}

func (e *reverseFrameCancellation) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *reverseFrameCancellation) Commit(ctx context.Context, rows []Mutation) error {
	if err := e.Engine.Commit(ctx, rows); err != nil {
		return err
	}
	for _, row := range rows {
		if !row.Delete && strings.HasPrefix(string(row.Key), "family/") && strings.HasSuffix(string(row.Key), "/head") {
			var h familyHeader
			if json.Unmarshal(row.Value, &h) == nil && !h.Frame && e.fired.CompareAndSwap(false, true) {
				e.cancel()
			}
		}
	}
	return nil
}
func TestRepeatedFrameReversePreservesNewWorkAcrossInterruptedProjection(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest("badger", strings.Repeat("a", 64), shards, 64<<20)
			m.DetectorFormat = 2
			root := filepath.Join(t.TempDir(), "db")
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { l.Close() }()
			if err = l.EnableConcurrentEvidence(); err != nil {
				t.Fatal(err)
			}
			if err = l.EnableRepeatedFrames(); err != nil {
				t.Fatal(err)
			}
			policy := checkedPolicy(t)
			expected := map[string][]byte{}
			for i := 0; i < 9; i++ {
				key := fmt.Sprintf("repeated/family/%d", i)
				f := repeatedFrameFixture()
				f.ID = fmt.Sprint(i)
				owner, _ := m.RouteFamily(key)
				if err = l.WithOwner(owner, func(e Engine) error {
					directory, _ := json.Marshal(key)
					if err := e.Commit(ctx, []Mutation{{Record: Record{familyDirectoryKey(key), directory}}}); err != nil {
						return err
					}
					store := repeatedFramesStore{e}
					digest, err := store.Apply(ctx, key, f, "", "initial")
					if err != nil {
						return err
					}
					// This is work committed AFTER activation, which snapshot rollback loses.
					f.Evidence[0].Event = "new-delivery"
					f.Evidence[0].Timestamp += 37
					f.Exempt = !f.Exempt
					_, err = store.Apply(ctx, key, f, digest, "after-activation")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				expected[key], _ = json.Marshal(f)
			}
			cancelled, cancel := context.WithCancel(ctx)
			defer cancel()
			fired := &atomic.Bool{}
			for _, shard := range l.shards {
				shard.engine = &reverseFrameCancellation{shard.engine, cancel, fired}
			}
			if err = l.RollbackRepeatedFrames(cancelled, policy); !errors.Is(err, context.Canceled) || !fired.Load() {
				t.Fatal("reverse interruption not exposed", err)
			}
			for _, shard := range l.shards {
				shard.engine = shard.engine.(*reverseFrameCancellation).Engine
			}
			if _, err = NewNativeDetectorWorkerStore(ctx, l, frontier.StoreParams{}, policy, nil); err == nil || !strings.Contains(err.Error(), "rollback is incomplete") {
				t.Fatal("workers opened partial rollback", err)
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.RollbackRepeatedFrames(ctx, policy); err != nil {
				t.Fatal(err)
			}
			if l.manifest.Version != 6 || l.manifest.RepeatedFrames || l.repeatedFrames.Load() {
				t.Fatal("old format published incorrectly")
			}
			for key, raw := range expected {
				owner, _ := l.manifest.RouteFamily(key)
				if err = l.WithReadView(ctx, owner, func(r Reader) error {
					got, _, err := (FamilyParts{evidenceReaderEngine{r}}).Load(ctx, key)
					if err == nil && !equalFamilyJSON(raw, got) {
						t.Fatal("postactivation observations lost during reverse", key)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			// Repeating a completed rollback is harmless; it never restores old data.
			if err = l.RollbackRepeatedFrames(ctx, policy); err != nil {
				t.Fatal(err)
			}
		})
	}
}
