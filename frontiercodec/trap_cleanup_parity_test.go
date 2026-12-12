package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
)

func TestNativeTrapCleanupPreservesLegacySurvivingEvidence(t *testing.T) {
	ctx := context.Background()
	settings := trap.Default()
	legacy, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), Traps: &settings})
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	policy := checkedPolicy(t)
	legacy.SetProtection(policy)
	signature := make([]uint64, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	for page := 0; page < 3; page++ {
		for i, host := range []string{"blocked.test", "safe.test", "other.test"} {
			_, err = legacy.ObserveTrap(ctx, trap.Observation{URI: fmt.Sprintf("https://%s/%d", host, page), Site: host, Signature: signature, Tokens: 20, Links: 12, Patterns: []uint64{1, 2}, Targets: []uint64{uint64(page*3 + i + 1)}, Destinations: []string{"blocked.test", "safe.test", "other.test"}, CrossSiteLinks: 1})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	export := func() []frontier.ReplayDetectorRecord {
		var b bytes.Buffer
		if _, err := legacy.ReplayFamilies(ctx, &b, func(string) bool { return false }); err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(&b)
		var rows []frontier.ReplayDetectorRecord
		for {
			var row frontier.ReplayFamilyRecord
			if err := dec.Decode(&row); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, frontier.ReplayDetectorRecord{Key: row.Key, Value: row.Value})
		}
		return rows
	}
	rows := export()
	if len(rows) == 0 {
		t.Fatal("no retained family")
	}
	m, _ := NewManifest("pebble", strings.Repeat("9", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.ImportDetectorPage(ctx, m.SourceSHA256, rows, policy); err != nil {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if err = legacy.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = l.PurgeDetectorFamilies(ctx, match); err != nil {
		t.Fatal(err)
	}
	expected := export()
	if len(expected) != len(rows) {
		t.Fatal("control lost surviving family")
	}
	for _, row := range expected {
		owner, _ := m.RouteFamily(row.Key)
		var want trap.Family
		if err = json.Unmarshal(row.Value, &want); err != nil {
			t.Fatal(err)
		}
		if len(want.Observations) == 0 {
			t.Fatal("control has no surviving observations")
		}
		if err = l.WithReadView(ctx, owner, func(r Reader) error {
			got, _, err := (FamilyParts{evidenceReaderEngine{r}}).LoadTrap(ctx, row.Key)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatal("native cleanup changed retained trap evidence")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
