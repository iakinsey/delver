package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	next "github.com/iakinsey/delver/originfrontier"
)

// The caller supplies already protected captured metadata. These are supported
// engine checkpoints of settled private fixtures, not copies of changing DB
// files. The handle holds the ordinary exclusive owner lock, performs no
// application mutations and disables compaction. Engine OPEN may rotate its
// OPTIONS/WAL files. Mutable cold caches are rebuilt independently per run.
func checkpointNativeFixture(ctx context.Context, source, want, destination string) error {
	abs, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	resolved, resolveErr := filepath.EvalSymlinks(abs)
	parent, parentErr := filepath.EvalSymlinks(filepath.Dir(destination))
	if resolveErr != nil || parentErr != nil || !strings.HasPrefix(resolved, "/var/lib/delver-experiments/") || !strings.HasPrefix(parent+string(filepath.Separator), "/var/lib/delver-experiments/") || resolved != abs || parent != filepath.Dir(destination) || len(want) != 64 {
		return errors.New("verified private source manifest required")
	}
	return checkpointNativeFixtureOwned(ctx, abs, want, destination)
}
func checkpointNativeFixtureOwned(ctx context.Context, source, want, destination string) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != want {
		return errors.New("source ownership manifest checksum mismatch")
	}
	layout, err := next.ReadLayout(source)
	if err != nil {
		return err
	}
	if _, e := os.Lstat(destination); !os.IsNotExist(e) {
		return errors.New("checkpoint destination must not exist")
	}
	cache := pebble.NewCache(1 << 20)
	defer cache.Unref()
	var stores []*pebble.DB
	defer func() {
		for _, db := range stores {
			err = errors.Join(err, db.Close())
		}
	}()
	for _, shard := range layout.Shards {
		if filepath.Dir(shard.Path) != filepath.Dir(source) {
			return errors.New("fixture shard lies outside its owner")
		}
		info, e := os.Lstat(shard.Path)
		if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("fixture shard must be an owned directory")
		}
		db, e := pebble.Open(shard.Path, &pebble.Options{ErrorIfNotExists: true, DisableAutomaticCompactions: true, Cache: cache})
		if e != nil {
			return e
		}
		stores = append(stores, db)
	}
	if err = os.Mkdir(destination, 0700); err != nil {
		return err
	}
	nextLayout := layout
	nextLayout.Shards = append([]next.PhysicalShard(nil), layout.Shards...)
	for n, db := range stores {
		if err = ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(destination, filepath.Base(layout.Shards[n].Path))
		if err = db.Checkpoint(path); err != nil {
			return err
		}
		nextLayout.Shards[n].Path = path
	}
	after, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if string(after) != string(raw) {
		return errors.New("source ownership changed during checkpoint")
	}
	for _, db := range stores {
		err = errors.Join(err, db.Close())
	}
	stores = nil
	if err != nil {
		return err
	}
	if err = next.WriteLayout(filepath.Join(destination, "ownership.json"), nextLayout); err != nil {
		return err
	}
	proof, _ := json.Marshal(map[string]interface{}{"complete": true, "source_layout_sha256": want, "shards": len(nextLayout.Shards), "source_manifest_unchanged": true, "mutable_caches_copied": false, "method": "supported exclusive-owner Pebble checkpoints; no application mutations"})
	if err = os.WriteFile(filepath.Join(destination, "fixture-checkpoint.json"), proof, 0600); err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(destination, "fixture-checkpoint.json"))
	if err != nil {
		return err
	}
	err = errors.Join(f.Sync(), f.Close())
	if err != nil {
		return err
	}
	dir, err := os.Open(destination)
	if err != nil {
		return err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(proof, '\n'))
	return err
}
