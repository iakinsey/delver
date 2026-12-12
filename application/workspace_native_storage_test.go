package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeStorageInspectionDoesNotOpenOrFollowExternalFiles(t *testing.T) {
	root := t.TempDir()
	shard := filepath.Join(root, "shard.pebble")
	if err := os.Mkdir(shard, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard, "000001.sst"), []byte("sst"), 0600); err != nil {
		t.Fatal(err)
	}
	// Not a valid database: status must use file metadata, not an owner open.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(shard, "external")); err != nil {
		t.Fatal(err)
	}
	value, err := inspectOriginFrontierFiles(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(map[string]interface{})
	disk := result["disk"].(map[string]int64)
	if result["backend"] != OriginFrontierBackend || disk["bytes"] != 3 || disk["allocated_bytes"] < 3 {
		t.Fatal(result)
	}
	if _, ok := disk["estimated_obsolete_bytes"]; ok {
		t.Fatal("fabricated Badger discard estimate")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = inspectOriginFrontierFiles(ctx, root); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
