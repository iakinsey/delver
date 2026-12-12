package frontier

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

// Same detector mutation and input policy as the frontierlab typed-parts
// benchmark. Unlike the older measurement-only family benchmark, this runs the
// full existing AdvanceFamily algorithm before the synchronous legacy write.
func BenchmarkCapturedCompactTrapAdvance(b *testing.B) {
	var policy protection.RecoveryPolicy
	raw, err := os.ReadFile(os.Getenv("DELVER_FRONTIERLAB_POLICY"))
	if err != nil {
		b.Fatal(err)
	}
	if err = json.Unmarshal(raw, &policy); err != nil {
		b.Fatal(err)
	}
	if err = policy.Validate(); err != nil {
		b.Fatal(err)
	}
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_FAMILIES"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var families []trap.Family
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		var row ReplayFamilyRecord
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		_, changed, err := protection.SanitizeJSON(row.Value, matcher.Matches)
		if err != nil {
			b.Fatal(err)
		}
		if changed {
			continue
		}
		var family trap.Family
		if err = json.Unmarshal(row.Value, &family); err != nil {
			b.Fatal(err)
		}
		if len(family.Observations) == 0 {
			b.Fatal("captured family lacks observations")
		}
		families = append(families, family)
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if len(families) < 1 || len(families) > 32 {
		b.Fatal("1–32 protected captured trap families required")
	}
	db, err := badger.Open(frontierOptions(filepath.Join(b.TempDir(), "db"), 64))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	expected := make([]trap.Family, len(families))
	ctx := context.Background()
	settings := trap.Default()
	for i, family := range families {
		encoded, err := encodeCompactTrapFamily(family)
		if err != nil {
			b.Fatal(err)
		}
		if err = db.Update(func(tx *badger.Txn) error { return tx.Set([]byte(fmt.Sprintf("trap/family/%d", i)), encoded) }); err != nil {
			b.Fatal(err)
		}
		raw, _ := json.Marshal(family)
		if err = json.Unmarshal(raw, &expected[i]); err != nil {
			b.Fatal(err)
		}
	}
	observation := func(i int) trap.Observation {
		f := families[i]
		last := f.Observations[len(f.Observations)-1]
		return trap.Observation{Site: last.Site, URI: last.URI, Patterns: f.Patterns, Targets: f.URLs, Destinations: f.Destinations, Links: last.Links, CrossSiteLinks: last.CrossSiteLinks}
	}
	written := uint64(0)
	cpu := capturedFamilyCPU(b)
	b.ReportAllocs()
	b.ResetTimer()
	for step := 0; step < b.N; step++ {
		i := step % len(families)
		key := fmt.Sprintf("trap/family/%d", i)
		if err = ctx.Err(); err != nil {
			b.Fatal(err)
		}
		err = db.Update(func(tx *badger.Txn) error {
			var family trap.Family
			if err := read(tx, key, &family); err != nil {
				return err
			}
			family = trap.AdvanceFamily(family, observation(i), &settings).Family
			encoded, err := encodeCompactTrapFamily(family)
			if err != nil {
				return err
			}
			written += uint64(len(key) + len(encoded))
			return tx.Set([]byte(key), encoded)
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric((capturedFamilyCPU(b)-cpu)/float64(b.N), "cpu-s/update")
	b.ReportMetric(float64(written)/float64(b.N), "logical-written-B/update")
	b.ReportMetric(float64(len(families)), "captured_families")
	for step := 0; step < b.N; step++ {
		i := step % len(families)
		expected[i] = trap.AdvanceFamily(expected[i], observation(i), &settings).Family
	}
	for i, want := range expected {
		err = db.View(func(tx *badger.Txn) error {
			var got trap.Family
			if err := read(tx, fmt.Sprintf("trap/family/%d", i), &got); err != nil {
				return err
			}
			if !reflect.DeepEqual(got, want) {
				return fmt.Errorf("captured detector state diverged")
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}
