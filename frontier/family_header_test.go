package frontier

import (
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/stretchr/testify/require"
)

func legacyClosestTrapFamily(tx *badger.Txn, ids map[string]bool, signature []uint64, minimum float64) (TrapFamily, float64, error) {
	family, best := TrapFamily{}, float64(0)
	for id := range ids {
		var f TrapFamily
		if err := read(tx, "trap/family/"+id, &f); err != nil {
			return TrapFamily{}, 0, err
		}
		score := trap.Similarity(signature, f.Signature)
		if score >= minimum && (score > best || score == best && id < family.ID) {
			family, best = f, score
		}
	}
	return family, best, nil
}

func TestTrapFamilyHeaderPreservesFullDecisionAndEvidence(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	base := make([]uint64, 64)
	for n := range base {
		base[n] = uint64(n + 1)
	}
	ids := map[string]bool{}
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		for n := 0; n < 64; n++ {
			id := fmt.Sprintf("family-%03d", n)
			ids[id] = true
			signature := append([]uint64(nil), base...)
			if n > 1 {
				signature[n%64]++
			}
			f := TrapFamily{ID: id, Signature: signature, SitePatterns: map[string][]uint64{"site.test": {1, 2, 3}}, Patterns: []uint64{7, 8}, URLs: []uint64{11, 12}, Destinations: []string{"other.test"}}
			for at := 0; at < 100; at++ {
				f.Observations = append(f.Observations, TrapMeasurement{Site: "site.test", URI: fmt.Sprintf("https://site.test/%d", at), Novelty: .2, Redundancy: .9})
			}
			if err := write(tx, "trap/family/"+id, f); err != nil {
				return err
			}
		}
		return nil
	}))
	for _, candidates := range []map[string]bool{{}, {"family-000": true}, {"family-004": true}, ids} {
		for _, minimum := range []float64{.8, 1, 1.1} {
			require.NoError(t, s.view(func(tx *badger.Txn) error {
				before, oldScore, err := legacyClosestTrapFamily(tx, candidates, base, minimum)
				if err != nil {
					return err
				}
				after, score, err := closestTrapFamily(tx, candidates, base, minimum)
				require.Equal(t, before, after)
				require.Equal(t, oldScore, score)
				return err
			}))
		}
	}
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		return tx.Set([]byte("trap/family/bad"), []byte(`{"signature":"invalid"}`))
	}))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		_, _, before := legacyClosestTrapFamily(tx, map[string]bool{"bad": true, "family-000": true}, base, .9)
		_, _, after := closestTrapFamily(tx, map[string]bool{"bad": true, "family-000": true}, base, .9)
		require.Error(t, before)
		require.Error(t, after)
		return nil
	}))
}

func TestRepeatedFamilyHeaderPreservesActiveDecision(t *testing.T) {
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	for _, epoch := range []string{s.repeatedEpoch, "old"} {
		for _, support := range []int{0, settings.MinimumSites, settings.MinimumSites + 1} {
			for _, exempt := range []bool{false, true} {
				f := repeatedFamily{Family: repetition.Family{ID: "family", Epoch: epoch, SupportSites: support, Exempt: exempt}, Evidence: []repeatedEvidence{{Site: "site.test"}}}
				require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "repeated/family/family", f) }))
				require.NoError(t, s.view(func(tx *badger.Txn) error {
					var full repeatedFamily
					if err := read(tx, "repeated/family/family", &full); err != nil {
						return err
					}
					expected := full.Epoch == s.repeatedEpoch && full.SupportSites >= settings.MinimumSites && !full.Exempt
					active, err := s.repeatedFamilyActive(tx, "family")
					require.Equal(t, expected, active)
					return err
				}))
			}
		}
	}
}
