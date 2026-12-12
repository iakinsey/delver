package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSanitizedTrapCleanupFencesOlderDecoderAndSurvivesRestart(t *testing.T) {
	type oldManifest struct {
		TrapEvents           bool                   `json:"trap_events,omitempty"`
		RepeatedFrames       bool                   `json:"repeated_frames,omitempty"`
		DetectorFormat       int                    `json:"detector_format,omitempty"`
		EvidenceReceiptScope string                 `json:"evidence_receipt_scope,omitempty"`
		Version              int                    `json:"version"`
		AllocationBase       uint64                 `json:"allocation_base"`
		Engine               string                 `json:"engine"`
		SourceSHA256         string                 `json:"source_sha256"`
		BudgetBytes          int64                  `json:"budget_bytes"`
		Buckets              [VirtualBuckets]uint16 `json:"buckets"`
		Owners               []Owner                `json:"owners"`
	}
	decodeOld := func(raw []byte) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		var old oldManifest
		return d.Decode(&old)
	}
	m, err := NewManifest("pebble", strings.Repeat("a", 64), 2, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "db")
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if l != nil {
			l.Close()
		}
	}()
	raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeOld(raw); err != nil {
		t.Fatal("legacy decoder fixture does not match previous schema", err)
	}
	if err := l.requireSanitizedTrapCleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeOld(raw); err == nil || !strings.Contains(err.Error(), "sanitized_trap_cleanup") {
		t.Fatal("old binary could interpret RetainHead as deletion", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got := l.manifest
	if !got.SanitizedTrapCleanup {
		t.Fatal("cleanup format fence was not durable")
	}
	got.SanitizedTrapCleanup = false
	if !reflect.DeepEqual(got, m) {
		t.Fatal("cleanup format activation changed unrelated ownership or configuration")
	}
}
