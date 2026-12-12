package capture

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
)

func TestPrimaryProjectionCurrentMetadataAndCloneRecovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	input := filepath.Join(root, "primary.gz")
	f, err := os.Create(input)
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(f)
	enc := json.NewEncoder(z)
	for i, state := range []string{"pending", "reserved", "dispatched", "completed", "failed", "trap_parked"} {
		terminal := 0
		if state == "completed" || state == "failed" {
			terminal = 1
		}
		row := map[string]interface{}{"id": i + 1, "site": "site.test", "http_origin": "https://site.test", "candidate": map[string]interface{}{"sequence": i + 100, "state": state, "terminal": terminal, "next_attempt": 1234, "request": map[string]interface{}{"uri": fmt.Sprintf("https://site.test/%d", i), "depth": 3, "hops": 2, "attempt": 2, "frontier_generation": "generation", "request_id": "delivery"}}}
		if err = enc.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(input)
	sum := sha256.Sum256(raw)
	expected := hex.EncodeToString(sum[:])
	output := filepath.Join(root, "projection.gz")
	counts, err := WritePrimaryProjection(ctx, input, expected, output, 4, policy)
	if err != nil || counts.Scanned != 6 || counts.Active != 3 || counts.CloneRecovered != 2 {
		t.Fatal(counts, err)
	}
	raw, _ = os.ReadFile(output)
	sum = sha256.Sum256(raw)
	for _, shards := range []int{1, 2, 4, 8} {
		cores, got, err := LoadProjection(ctx, output, hex.EncodeToString(sum[:]), Spec{OwnersSHA256: expected, RecordsSHA256: expected, Shards: shards}, policy.DestinationDigest())
		if err != nil || got != counts {
			t.Fatal(got, err)
		}
		n := 0
		for _, core := range cores {
			for _, w := range core.Snapshot() {
				n++
				if w.Depth != 3 || w.Hops != 2 || w.ReadyAt != 1234 || !strings.Contains(w.Extra, `"frontier_generation":"generation"`) {
					t.Fatal("metadata changed", w)
				}
			}
		}
		if n != 3 {
			t.Fatal(n)
		}
	}
	if _, err = WritePrimaryProjection(ctx, input, strings.Repeat("0", 64), filepath.Join(root, "bad.gz"), 4, policy); err == nil {
		t.Fatal("accepted bad source hash")
	}
	if _, err = os.Stat(filepath.Join(root, "bad.gz")); !os.IsNotExist(err) {
		t.Fatal("invalid fixture became visible", err)
	}
	if _, err = policy.Trigger("https://site.test/", "synthetic", "crawl", "run", 0); err != protection.ErrBlocked {
		t.Fatal(err)
	}
	if _, err = WritePrimaryProjection(ctx, input, expected, filepath.Join(root, "blocked.gz"), 4, policy); err == nil {
		t.Fatal("accepted a stale protection cohort")
	}
}
