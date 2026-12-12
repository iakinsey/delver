package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

// Measures evidence storage/analysis only, not HTML throughput. Input is an
// owner-exported capture, rechecked against current protection before use.
func BenchmarkCapturedTrapAdvance(b *testing.B) {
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
		var row struct{ Value json.RawMessage }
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
	for _, mode := range []string{"full", "selected"} {
		b.Run(mode, func(b *testing.B) {
			e, err := openEngine(os.Getenv("DELVER_FRONTIERLAB_ENGINE"), filepath.Join(b.TempDir(), "db"), 64<<20)
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			counted := &countedFamilyWrites{Engine: e}
			s := FamilyParts{counted}
			ctx := context.Background()
			settings := trap.Default()
			digests := make([]string, len(families))
			expected := make([]trap.Family, len(families))
			for i, family := range families {
				key := fmt.Sprint(i)
				digests[i], err = s.ApplyTrap(ctx, key, family, "", "initial")
				if err != nil {
					b.Fatal(err)
				}
				encoded, _ := json.Marshal(family)
				if err = json.Unmarshal(encoded, &expected[i]); err != nil {
					b.Fatal(err)
				}
			}
			observation := func(i, step int) trap.Observation {
				f := families[i]
				last := f.Observations[len(f.Observations)-1]
				return trap.Observation{Site: last.Site, URI: last.URI, Patterns: f.Patterns, Targets: f.URLs, Destinations: f.Destinations, Links: last.Links, CrossSiteLinks: last.CrossSiteLinks}
			}
			counted.written = 0
			cpu := capturedFamilyCPU(b)
			b.ReportAllocs()
			b.ResetTimer()
			for step := 0; step < b.N; step++ {
				i := step % len(families)
				key := fmt.Sprint(i)
				o := observation(i, step)
				op := fmt.Sprintf("event-%d", step)
				if mode == "full" {
					family, _, err := s.LoadTrap(ctx, key)
					if err != nil {
						b.Fatal(err)
					}
					next := trap.AdvanceFamily(family, o, &settings)
					digests[i], err = s.ApplyTrap(ctx, key, next.Family, digests[i], op)
					if err != nil {
						b.Fatal(err)
					}
				} else {
					next, err := s.PrepareTrapAdvance(ctx, key, o, settings)
					if err != nil {
						b.Fatal(err)
					}
					digests[i], err = s.CommitTrapAdvance(ctx, key, op, next)
					if err != nil {
						b.Fatal(err)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric((capturedFamilyCPU(b)-cpu)/float64(b.N), "cpu-s/update")
			b.ReportMetric(float64(counted.written)/float64(b.N), "logical-written-B/update")
			b.ReportMetric(float64(len(families)), "captured_families")
			// Independently replay every operation after timing, then compare the
			// complete exported evidence. Missing vectors cannot pass this check.
			for step := 0; step < b.N; step++ {
				i := step % len(families)
				expected[i] = trap.AdvanceFamily(expected[i], observation(i, step), &settings).Family
			}
			for i, want := range expected {
				got, _, err := s.LoadTrap(ctx, fmt.Sprint(i))
				if err != nil || !reflect.DeepEqual(got, want) {
					b.Fatal("captured detector state diverged", err)
				}
			}
		})
	}
}
