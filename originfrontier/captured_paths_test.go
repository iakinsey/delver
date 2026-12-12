package originfrontier

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Callers resolve symlinks and reject changes to the requested shard path before
// this check. Captures must remain under an isolated experiment or cache tree,
// independently of the operator's username and home-directory layout.
func isolatedCapturedShardPath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	roots := []string{"/var/lib/delver-experiments"}
	if cache, err := os.UserCacheDir(); err == nil && filepath.IsAbs(cache) {
		roots = append(roots, filepath.Join(cache, "delver-validation"))
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func TestCapturedShardPathRequiresIsolatedDescendant(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(cache, "delver-validation")
	for _, tc := range []struct {
		path string
		want bool
	}{
		{filepath.Join(root, "capture", "shard"), true},
		{"/var/lib/delver-experiments/capture/shard", true},
		{root, false},
		{root + "-other/shard", false},
		{"/var/lib/delver-experiments-other/shard", false},
		{"/var/lib/delver/run-data/workspace", false},
		{"relative/capture", false},
		{root + "/../production", false},
	} {
		if got := isolatedCapturedShardPath(tc.path); got != tc.want {
			t.Errorf("isolatedCapturedShardPath(%q)=%v, want %v", tc.path, got, tc.want)
		}
	}
}
