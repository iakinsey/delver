package frontiercodec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyOutcomeReceiptFormatCannotResume(t *testing.T) {
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 1, 16<<20)
	root := filepath.Join(t.TempDir(), "db")
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	legacy := m
	legacy.Version = 5
	raw, _ := json.Marshal(legacy)
	if err = os.WriteFile(filepath.Join(root, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(root); err == nil {
		opened.Close()
		t.Fatal("resumed incompatible experimental outcome receipts")
	}
	// A rejected open must not retain ownership or mutate the database.
	if err = WriteManifest(root, m); err != nil {
		t.Fatal(err)
	}
	opened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = opened.Close(); err != nil {
		t.Fatal(err)
	}
}
