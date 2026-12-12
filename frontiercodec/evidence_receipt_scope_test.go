package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestLegacyEvidenceScopeRequiresPristineReceipts(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "pristine"
		if existing {
			name = "legacy_receipts"
		}
		t.Run(name, func(t *testing.T) {
			s := workerStoreFixture(t, 2, 8, 8)
			ctx := context.Background()
			evidence, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer evidence.Close()
			evidence.SetProtection(s.policy)
			if existing {
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://fixture.test/"}}}
				if _, err = evidence.AccumulateEvidence(ctx, "old-native-delivery", c, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			original := s.lab.manifest
			s.lab.manifest.EvidenceReceiptScope = ""
			if err = WriteManifest(s.lab.root, s.lab.manifest); err != nil {
				t.Fatal(err)
			}
			err = s.lab.requireEvidenceReceiptScope(ctx, evidence)
			if existing {
				if err == nil {
					t.Fatal("legacy receipt identities were silently reused")
				}
				if s.lab.manifest.EvidenceReceiptScope != "" {
					t.Fatal("failed scope migration changed ownership")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := s.lab.manifest
			got.EvidenceReceiptScope = original.EvidenceReceiptScope
			a, _ := json.Marshal(got)
			b, _ := json.Marshal(original)
			if string(a) != string(b) {
				t.Fatal("scope stamp changed shard routing or IDs")
			}
			raw, err := os.ReadFile(filepath.Join(s.lab.root, "manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			var persisted Manifest
			if err = decodeManifest(raw, &persisted); err != nil || persisted.EvidenceReceiptScope != evidenceReceiptScope {
				t.Fatal("scope stamp not durable", err)
			}
		})
	}
}

// The pre-scope prototype decoder rejected unknown manifest fields. Keep that
// exact schema frozen here so stamping the new scope fences those binaries.
func TestEvidenceScopeFencesPreScopeManifestDecoder(t *testing.T) {
	type oldManifest struct {
		Version        int                    `json:"version"`
		AllocationBase uint64                 `json:"allocation_base"`
		Engine         string                 `json:"engine"`
		SourceSHA256   string                 `json:"source_sha256"`
		BudgetBytes    int64                  `json:"budget_bytes"`
		Buckets        [VirtualBuckets]uint16 `json:"buckets"`
		Owners         []Owner                `json:"owners"`
	}
	m, err := NewManifest("pebble", strings.Repeat("a", 64), 2, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	decode := func(raw []byte) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		var old oldManifest
		return d.Decode(&old)
	}
	if err = decode(raw); err == nil || !strings.Contains(err.Error(), "evidence_receipt_scope") {
		t.Fatal("older decoder accepted new analysis ownership", err)
	}
	m.EvidenceReceiptScope = ""
	raw, _ = json.Marshal(m)
	if err = decode(raw); err != nil {
		t.Fatal("frozen decoder does not represent the legacy schema", err)
	}
}
