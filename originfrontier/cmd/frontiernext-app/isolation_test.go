package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryRejectsForeignProjectPaths(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workspace"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw string
		bad bool
	}{
		{`{"resources":{"q":{"path":"/var/lib/delver-experiments/old/workspace/requests"}}}`, true},
		{`{"runs":[{"snapshot":{"path":"/var/lib/delver/production/frontier"}}]}`, true},
		{`{"config":{"proxy":"socks5h://127.0.0.1:5567"},"ids":[9007199254740993],"urls":["http://fixture.test/"]}`, false},
	} {
		if err := os.WriteFile(filepath.Join(root, "workspace", "crawls.json"), []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		err := checkExperimentRegistry(root)
		if (err != nil) != tc.bad {
			t.Fatal("registry path check", err, tc.bad)
		}
	}
}
