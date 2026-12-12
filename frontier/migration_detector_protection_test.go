package frontier

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

func TestDetectorMigrationInvalidatesProtectedFamiliesAndDependentRouting(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	params := StoreParams{Path: filepath.Join(root, "frontier")}
	s, err := OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	dirtyID, safeID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	signature := make(trap.HashVector, 64)
	for n := range signature {
		signature[n] = uint64(n + 1)
	}
	dirty := repetition.FamilyState{Family: repetition.Family{ID: dirtyID, Epoch: "epoch", Confirmed: true, Sites: 3}, Prototype: repetition.Profile{URI: "https://allowed.test/", Site: "allowed.test", Structure: signature}, Evidence: []repetition.Evidence{{Site: "blocked.test", Observation: repetition.Observation{URI: "https://blocked.test/page", Family: dirtyID}}}}
	safe := repetition.FamilyState{Family: repetition.Family{ID: safeID, Epoch: "epoch", Confirmed: true, Exempt: true, Sites: 3}, Prototype: repetition.Profile{URI: "https://independent.test/", Site: "independent.test", Structure: signature}}
	dirtyRaw, _ := json.Marshal(dirty)
	safeRaw, _ := json.Marshal(safe)
	siteRaw, _ := json.Marshal(repetition.SiteState{Host: repetition.Host{Site: "allowed.test", URI: "https://allowed.test/", Family: dirtyID}, Window: []repetition.Observation{{URI: "https://allowed.test/", Family: dirtyID}}})
	if err = s.update(func(tx *badger.Txn) error {
		for key, raw := range map[string][]byte{"repeated/family/" + dirtyID: dirtyRaw, "repeated/family/" + safeID: safeRaw, "repeated/site/allowed.test": siteRaw, "repeated/member/" + dirtyID + "/allowed.test": []byte("1"), "repeated/member/" + safeID + "/independent.test": []byte("2")} {
			if err := tx.Set([]byte(key), raw); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	if _, err = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	source, err := OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	source.SetProtection(policy)
	snapshot := policy.RecoveryPolicy()
	matcher := protection.NewMatcher(snapshot.Entries, snapshot.Targets)
	match := func(raw string) bool { return matcher.Matches(raw) || matcher.MatchesDomain(raw) }
	if match("https://independent.test/") || !match("https://blocked.test/") {
		t.Fatal("fixture policy must block only the targeted site")
	}
	if _, changed, err := protection.SanitizeJSON(safeRaw, match); err != nil || changed {
		t.Fatalf("safe fixture unexpectedly matches policy: changed=%v error=%v", changed, err)
	}
	seen := map[string][]byte{}
	cursor := ""
	for n := 0; n < 10; n++ {
		page, err := source.ReadDetectorMigrationPage(ctx, cursor, 1, match, func(row ReplayDetectorRecord) error {
			seen[row.Key] = append([]byte(nil), row.Value...)
			if len(row.Value) > 0 {
				if _, changed, err := protection.SanitizeJSON(row.Value, match); err != nil || changed {
					t.Fatalf("protected metadata exported: changed=%v error=%v", changed, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal("migration blocked by already quarantined evidence", err)
		}
		if page.Complete {
			break
		}
		if page.After == cursor {
			t.Fatal("migration cursor did not advance")
		}
		cursor = page.After
	}
	var restored repetition.FamilyState
	if err := json.Unmarshal(seen["repeated/family/"+safeID], &restored); err != nil || restored.ID != safe.ID || !restored.Exempt || restored.Sites != safe.Sites || restored.Prototype.URI != safe.Prototype.URI || len(restored.Prototype.Structure) != 64 {
		t.Fatalf("unrelated family or exemption changed: present=%v error=%v", len(seen["repeated/family/"+safeID]) > 0, err)
	}
	for _, key := range []string{"repeated/family/" + dirtyID, "repeated/site/allowed.test", "repeated/member/" + dirtyID + "/allowed.test"} {
		if raw, ok := seen[key]; !ok || len(raw) != 0 {
			t.Fatalf("missing explicit invalidation for %s", key)
		}
	}
}
