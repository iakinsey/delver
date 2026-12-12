package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// This gate consumes an explicitly prepared, registered private clone. It never
// creates a raw production copy itself and never instantiates network workers.
func TestOriginCatalogRealMigrationRoundTrip(t *testing.T) {
	if os.Getenv("DELVER_ORIGIN_REAL_MIGRATION") != "1" {
		t.Skip("set DELVER_ORIGIN_REAL_MIGRATION=1 with a registered local clone")
	}
	root, clone := os.Getenv("DELVER_ORIGIN_REPLAY_ROOT"), os.Getenv("DELVER_ORIGIN_MIGRATION_CLONE")
	require.NotEmpty(t, root)
	require.NotEmpty(t, clone)
	abs, err := filepath.Abs(clone)
	require.NoError(t, err)
	require.NotEqual(t, filepath.Join(root, "replay-input/frontier"), abs, "the verified baseline is immutable")
	params := realCatalogParameters(t, root)
	params.Path = abs
	policy := realCatalogPolicy(t, root)
	ctx := context.Background()
	preparedCopy := verifyRealPreparedClone(t, root, abs)
	s, err := OpenStore(params)
	require.NoError(t, err)
	s.SetProtection(policy)
	defer func() { require.NoError(t, s.Close()) }()
	initial, err := s.OriginCatalogStatus(ctx)
	require.NoError(t, err)
	require.Zero(t, initial.Version, "a legacy clone is required")
	// Apply the currently captured restrictions through the owning purge path
	// before materializing any new ID projection or comparison artifacts.
	policyState := policy.RecoveryPolicy()
	matcher := protection.NewMatcher(policyState.Entries, policyState.Targets).Matches
	var scanned int64
	lastProgress := time.Time{}
	phase := "sanitizing"
	cleanupContext := protection.WithCleanupReporter(ctx, func(n int64) {
		scanned += n
		if time.Since(lastProgress) >= 5*time.Second {
			status, err := json.Marshal(map[string]interface{}{"phase": phase, "scanned": scanned, "policy": policyState.Digest})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(root, "real-native-protection-progress.json"), status, 0600))
			lastProgress = time.Now()
		}
	})
	if !preparedCopy {
		require.NoError(t, s.PurgeMatching(cleanupContext, matcher))
		phase = "verifying"
		require.NoError(t, s.VerifyNoMatches(cleanupContext, matcher))
	}
	status, err := json.Marshal(map[string]interface{}{"phase": "complete", "scanned": scanned, "policy": policyState.Digest})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "real-native-protection-progress.json"), status, 0600))

	type digest [32]byte
	var excluded int64
	// Hashes include the complete canonical candidate, not only scheduling
	// fields. The map is bounded by the tested capture size; no body is read.
	expected := map[digest]digest{}
	check := func(build bool) int64 {
		var count int64
		require.NoError(t, s.view(func(tx *badger.Txn) error {
			prefix, err := primaryPrefix(tx)
			if err != nil {
				return err
			}
			options := badger.DefaultIteratorOptions
			options.Prefix, options.PrefetchValues = []byte(prefix), false
			it := tx.NewIterator(options)
			defer it.Close()
			for it.Seek(options.Prefix); it.ValidForPrefix(options.Prefix); it.Next() {
				var c Candidate
				if err := readStored(tx, string(it.Item().Key()), &c); err != nil {
					return err
				}
				if err := policy.Check(c.Request.URI); errors.Is(err, protection.ErrBlocked) {
					if build {
						excluded++
					}
					continue
				} else if err != nil {
					return err
				}
				raw, err := json.Marshal(c)
				if err != nil {
					return err
				}
				key, value := digest(sha256.Sum256([]byte(c.Request.URI))), digest(sha256.Sum256(raw))
				if build {
					if _, exists := expected[key]; exists {
						return fmt.Errorf("duplicate canonical candidate")
					}
					expected[key] = value
				} else if want, exists := expected[key]; !exists || want != value {
					return fmt.Errorf("canonical state mismatch at record %d", count)
				}
				count++
			}
			return nil
		}))
		if !build {
			require.EqualValues(t, len(expected), count)
		}
		return count
	}
	count := check(true)
	require.GreaterOrEqual(t, count, int64(1_000_000))
	before, err := s.Counts()
	require.NoError(t, err)
	invariants := realMigrationInvariants(t, s)
	started := time.Now()
	proof := map[string]interface{}{"records": count, "policy_suppressed_legacy_records": excluded, "prepared_copy_verified": preparedCopy, "phases": map[string]float64{}, "complete": false}
	phases := proof["phases"].(map[string]float64)
	save := func(phase string) {
		phases[phase] = time.Since(started).Seconds()
		raw, err := json.MarshalIndent(proof, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, "real-native-migration-proof.json"), raw, 0600))
		t.Logf("%s: %d eligible records, elapsed %.1fs", phase, count, time.Since(started).Seconds())
	}
	reopen := func() {
		require.NoError(t, s.Close())
		s, err = OpenStore(params)
		require.NoError(t, err)
		s.SetProtection(policy)
	}
	for pass := 0; ; pass++ {
		state, err := s.PrepareOriginCatalog(ctx, 128)
		require.NoError(t, err)
		if pass == 16 {
			reopen()
		}
		if state.Phase == "ready" {
			break
		}
		if pass%1000 == 0 {
			save("preparing")
		}
	}
	save("prepared")
	for pass := 0; ; pass++ {
		state, err := s.VerifyOriginCatalog(ctx, 128)
		require.NoError(t, err)
		if pass == 16 {
			reopen()
		}
		if state.Verified {
			break
		}
	}
	save("verified")
	require.NoError(t, s.ActivateOriginCatalog(ctx, func() error { return nil }))
	for pass := 0; ; pass++ {
		state, err := s.CompactOriginCatalog(ctx, 128)
		require.NoError(t, err)
		if pass == 16 {
			reopen()
		}
		if state.Compacted {
			break
		}
	}
	check(false)
	after, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, invariants, realMigrationInvariants(t, s), "staging, receipts, retries, observations, and counters must remain unchanged")
	save("canonical_state_equal")
	// New pending, completed and unacknowledged reserved work must all survive
	// downgrade. These are synthetic metadata operations, never HTTP requests.
	for _, disposition := range []string{"completed", "pending", "reserved"} {
		sentinel := ""
		for n := len(expected) + 1; ; n++ {
			sentinel = fmt.Sprintf("http://origin-roundtrip-%s.fixture.test/new/%d", disposition, n)
			if _, exists := expected[digest(sha256.Sum256([]byte(sentinel)))]; !exists {
				break
			}
		}
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: sentinel}))
		var c Candidate
		require.NoError(t, s.view(func(tx *badger.Txn) error { return s.readCandidate(tx, sentinel, &c) }))
		if disposition != "pending" {
			c, err = s.Reserve(ctx, c)
			require.NoError(t, err)
			if disposition == "completed" {
				require.NoError(t, s.Published(c))
				require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
			}
		}
		require.NoError(t, s.view(func(tx *badger.Txn) error {
			if err := s.readCandidate(tx, sentinel, &c); err != nil {
				return err
			}
			raw, err := json.Marshal(c)
			if err != nil {
				return err
			}
			expected[digest(sha256.Sum256([]byte(c.Request.URI)))] = digest(sha256.Sum256(raw))
			return nil
		}))
	}
	proof["post_activation_states"] = []string{"completed", "pending", "reserved"}
	invariants = realMigrationInvariants(t, s)
	for pass := 0; ; pass++ {
		state, err := s.RestoreLegacyOriginCatalog(ctx, 128, func() error { return nil })
		require.NoError(t, err)
		if pass == 16 {
			reopen()
		}
		if pass%1000 == 0 {
			save("restoring_" + state.RestorePhase)
		}
		if state.Version == 0 {
			break
		}
	}
	save("legacy_projection_complete")
	check(false)
	save("legacy_state_equal")
	reopen()
	check(false)
	save("legacy_state_equal_after_reopen")
	require.Equal(t, invariants, realMigrationInvariants(t, s), "downgrade must preserve non-index state, including post-activation work")
	proof["complete"] = true
	save("legacy_state_equal_after_restart")
}

// An explicitly prepared copy is checked byte-for-byte before opening it. This
// reuses the completed storage-owned purge/verification instead of repeating
// the entire census simply because an identical isolated clone was made.
func verifyRealPreparedClone(t testing.TB, root, clone string) bool {
	t.Helper()
	path := os.Getenv("DELVER_ORIGIN_PREPARED_COPY_PROOF")
	if path == "" {
		return false
	}
	var proof struct {
		Path, Fingerprint, Policy string
		Sanitized                 bool
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &proof))
	require.True(t, proof.Sanitized)
	require.Equal(t, clone, proof.Path)
	require.Equal(t, realCatalogCapturedPolicy(t, root).Digest, proof.Policy)
	lock, err := os.Open(clone)
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	entries, err := os.ReadDir(clone)
	require.NoError(t, err)
	h := sha256.New()
	for _, entry := range entries {
		if entry.Name() == "LOCK" {
			continue
		}
		info, err := entry.Info()
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular())
		require.Zero(t, info.Mode()&os.ModeSymlink)
		file, err := os.Open(filepath.Join(clone, entry.Name()))
		require.NoError(t, err)
		digest := sha256.New()
		_, err = io.Copy(digest, file)
		require.NoError(t, file.Close())
		require.NoError(t, err)
		fmt.Fprintf(h, "%d:%s:%x\n", len(entry.Name()), entry.Name(), digest.Sum(nil))
	}
	require.Equal(t, proof.Fingerprint, fmt.Sprintf("%x", h.Sum(nil)), "prepared clone changed after its protection verification")
	return true
}

type realMigrationInvariant struct {
	SHA256  string
	Records int64
}

// Compare every permanent record outside the replaced primary/ordering
// namespaces. Expiring deduplication records retain their absolute deadlines;
// their expiry/replay behavior is checked separately rather than freezing time
// in Badger. Family encodings are compared as lossless decoded JSON.
func realMigrationInvariants(t testing.TB, s *Store) realMigrationInvariant {
	t.Helper()
	h := sha256.New()
	var count int64
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.PrefetchValues = false
		iterator := tx.NewIterator(options)
		defer iterator.Close()
		for iterator.Rewind(); iterator.Valid(); iterator.Next() {
			item := iterator.Item()
			key := string(item.Key())
			if strings.HasPrefix(key, "mc/") || strings.HasPrefix(key, "u/") || key == originCatalogMigrationKey || item.ExpiresAt() != 0 {
				continue
			}
			ordering := false
			for _, prefix := range legacyOrderingPrefixes {
				if strings.HasPrefix(key, prefix) {
					ordering = true
					break
				}
			}
			if ordering {
				continue
			}
			digestPart(h, item.Key())
			digestPart(h, []byte{item.UserMeta()})
			if err := item.Value(func(raw []byte) error {
				if familyKey(key) {
					var err error
					raw, err = decodeStored(key, raw)
					if err != nil {
						return err
					}
				}
				digestPart(h, raw)
				return nil
			}); err != nil {
				return err
			}
			count++
		}
		return nil
	}))
	return realMigrationInvariant{SHA256: fmt.Sprintf("%x", h.Sum(nil)), Records: count}
}
