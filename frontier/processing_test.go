package frontier

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestProcessingSelectionMatchesLegacyWindows(t *testing.T) {
	s := processingFixture(t, true, 2048)
	rng := rand.New(rand.NewSource(781))
	keys := [2][]string{}
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		for class := range keys {
			prefix := fmt.Sprintf("repeated/ready/%d/", class)
			opts := badger.DefaultIteratorOptions
			opts.Prefix, opts.PrefetchValues = []byte(prefix), false
			it := tx.NewIterator(opts)
			for it.Rewind(); it.Valid(); it.Next() {
				keys[class] = append(keys[class], string(it.Item().Key()))
			}
			it.Close()
		}
		return nil
	}))
	for trial := 0; trial < 90; trial++ {
		require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
			for class := range keys {
				cursor := ""
				if trial%3 != 0 {
					cursor = fmt.Sprintf("%s|%03d", keys[class][rng.Intn(len(keys[class]))], rng.Intn(128))
				}
				if err := write(tx, fmt.Sprintf("repeated/stage_cursor/%d", class), cursor); err != nil {
					return err
				}
			}
			if err := write(tx, "repeated/stage_step", rng.Uint64()%1000); err != nil {
				return err
			}
			return write(tx, "repeated/stage_deferral_step", rng.Uint64()%1000)
		}))
		// Exercise missing payloads and deleted seek keys, including cursors
		// that refer to those keys. A stale entry must still be acknowledged.
		if trial%10 == 9 {
			require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
				key := keys[trial%2][trial/10]
				if err := tx.Delete([]byte(key)); err != nil {
					return err
				}
				digest, first, err := chunkIdentity("discovery/" + key[len("repeated/ready/0/"):])
				if err != nil {
					return err
				}
				return tx.Delete([]byte(fmt.Sprintf("staged/%s/%08d", digest, first+trial%128)))
			}))
		}
		for _, limit := range []int{1, 3, 17, 127, 128, 256, 4096} {
			require.NoError(t, s.db.View(func(tx *badger.Txn) error {
				want, ready, err := legacyRepeatedDiscoveryWindow(s, tx, limit)
				require.NoError(t, err)
				got, actualReady, err := s.repeatedDiscoveryWindow(tx, limit)
				require.NoError(t, err)
				require.Equal(t, ready, actualReady)
				if trial < 9 {
					require.Equal(t, want, got, "trial=%d limit=%d", trial, limit)
				} else {
					// Physical tombstones now consume the bounded window. Keep the
					// legacy oracle for per-class live ordering and complete row values.
					full, _, err := legacyRepeatedDiscoveryWindow(s, tx, 4096)
					require.NoError(t, err)
					requirePhysicalWindowPrefix(t, full, got)
				}
				return nil
			}))
		}
	}
}

func TestProcessingPurgeMatchesLegacyState(t *testing.T) {
	s := processingFixture(t, true, 2048)
	processingFamilyFixture(t, s, 3)
	ctx := context.Background()
	for _, uri := range []string{"http://blocked.test/pending", "http://allowed.test/pending"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Origin: "http://blocked.test/source"}))
	}
	require.NoError(t, s.StageDiscovery(ctx, "cross-references", []message.FetcherRequest{
		{URI: "http://blocked.test/staged", Origin: "http://allowed.test/"},
		{URI: "http://allowed.test/staged", Origin: "http://blocked.test/", ScopeRoot: "http://blocked.test/"},
	}))
	var backup bytes.Buffer
	_, err := s.db.Backup(&backup, 0)
	require.NoError(t, err)
	settings := repetition.Default()
	copy, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "copy"), RepeatedPages: &settings, MaxPending: 2049})
	require.NoError(t, err)
	defer copy.Close()
	require.NoError(t, copy.db.DropAll())
	require.NoError(t, copy.db.Load(bytes.NewReader(backup.Bytes()), 16))
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}, {Site: "member-0.test"}}).Matches
	require.NoError(t, legacyPurgeMatching(copy, ctx, match))
	require.NoError(t, s.PurgeMatching(ctx, match))
	logicalState := func(store *Store) map[string]string {
		state := map[string]string{}
		require.NoError(t, store.db.View(func(tx *badger.Txn) error {
			it := tx.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()
			for it.Rewind(); it.Valid(); it.Next() {
				value, err := it.Item().ValueCopy(nil)
				if err != nil {
					return err
				}
				state[string(it.Item().Key())] = string(value)
			}
			return nil
		}))
		return state
	}
	require.Equal(t, logicalState(copy), logicalState(s), "every remaining logical key and value must match")
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, s.PurgeMatching(ctx, match), "repeated cleanup remains idempotent")
}

func TestProcessingPurgeMatchCacheIsBoundedAndExact(t *testing.T) {
	matcher := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}})
	calls := 0
	match := memoizePurgeMatch(func(raw string) bool {
		calls++
		return matcher.Matches(raw)
	})
	for i := 0; i < 20; i++ {
		for _, raw := range []string{"http://blocked.test/", "http://allowed.test/", "uri", "[::1]", "http://sub.blocked.test/path"} {
			require.Equal(t, matcher.Matches(raw), match(raw))
		}
	}
	require.Equal(t, 5, calls)
	for i := 0; i < 1100; i++ {
		raw := fmt.Sprintf("http://allowed.test/%d", i)
		require.Equal(t, matcher.Matches(raw), match(raw))
	}
	before := calls
	for i := 0; i < 2; i++ {
		require.False(t, match("http://not-cached.test/"))
	}
	require.Equal(t, before+2, calls, "a full cache does not keep growing")
	long := "http://allowed.test/" + strings.Repeat("x", 1024)
	before = calls
	longMatch := memoizePurgeMatch(func(raw string) bool { calls++; return matcher.Matches(raw) })
	longMatch(long)
	longMatch(long)
	require.Equal(t, before+2, calls, "long strings must not be retained")
	// Each operation gets a new cache; a later block cannot reuse a checked
	// negative from an earlier scan. Live policy checks never use this helper.
	newMatch := memoizePurgeMatch(protection.NewMatcher(nil, []protection.Target{{Site: "allowed.test"}}).Matches)
	require.True(t, newMatch("http://allowed.test/"))
}

func TestProcessingPurgeMatchCacheDoesNotRetainBackingContent(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	match := memoizePurgeMatch(func(raw string) bool { return false })
	for i := 0; i < 32; i++ {
		uri := fmt.Sprintf("http://allowed.test/%08d", i)
		// Diagnostic reference matching passes substrings of saved strings.
		// A short URL must not pin its whole original allocation in the cache.
		content := uri + strings.Repeat("x", 1<<20)
		match(content[:len(uri)])
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(match)
	require.Less(t, after.HeapAlloc, before.HeapAlloc+(4<<20), "short cached locations retained large backing content")
}

func TestProcessingSelectionBorrowingMatchesLegacy(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, empty := range []int{0, 1, 2} {
			s := processingFixture(t, mixed, 256)
			require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
				prefix := fmt.Sprintf("repeated/ready/%d/", empty)
				opts := badger.DefaultIteratorOptions
				opts.Prefix = []byte(prefix)
				it := tx.NewIterator(opts)
				defer it.Close()
				for it.Rewind(); it.Valid(); it.Next() {
					if err := tx.Delete(it.Item().KeyCopy(nil)); err != nil {
						return err
					}
				}
				return nil
			}))
			require.NoError(t, s.db.View(func(tx *badger.Txn) error {
				want, _, err := legacyRepeatedDiscoveryWindow(s, tx, 256)
				require.NoError(t, err)
				got, _, err := s.repeatedDiscoveryWindow(tx, 256)
				require.NoError(t, err)
				requirePhysicalWindowPrefix(t, want, got)
				return nil
			}))
			_, err := s.DrainDiscovery(context.Background(), 128)
			require.NoError(t, err)
		}
	}
}

// Deleted routing keys may occupy bounded work slots, but must never reorder
// or fabricate live entries in either priority class.
func requirePhysicalWindowPrefix(t *testing.T, want, got []discoveryEntry) {
	t.Helper()
	for class := 0; class < 2; class++ {
		expected := []discoveryEntry{}
		actual := []discoveryEntry{}
		for _, e := range want {
			if e.routeClass == class {
				expected = append(expected, e)
			}
		}
		for _, e := range got {
			if e.routeOnly {
				require.True(t, e.stale)
				require.Empty(t, e.key)
				continue
			}
			if e.routeClass == class {
				actual = append(actual, e)
			}
		}
		require.LessOrEqual(t, len(actual), len(expected))
		require.Equal(t, expected[:len(actual)], actual)
	}
}
