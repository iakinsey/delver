package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func realCatalogRoot(b *testing.B) string {
	b.Helper()
	root := os.Getenv("DELVER_ORIGIN_REPLAY_ROOT")
	if root == "" {
		b.Fatal("DELVER_ORIGIN_REPLAY_ROOT must identify the verified local checkpoint")
	}
	var status struct {
		Phase string `json:"phase"`
	}
	raw, e := os.ReadFile(filepath.Join(root, "local-projection-status.json"))
	require.NoError(b, e)
	require.NoError(b, json.Unmarshal(raw, &status))
	require.Equal(b, "passed", status.Phase)
	return root
}

func realCatalogPolicy(b testing.TB, root string) *protection.Policy {
	b.Helper()
	captured := realCatalogCapturedPolicy(b, root)
	p, e := protection.Open(filepath.Join(b.TempDir(), "policy.sqlite"))
	require.NoError(b, e)
	b.Cleanup(func() { require.NoError(b, p.Close()) })
	entries := append([]protection.Entry{}, captured.Entries...)
	for _, target := range captured.Targets {
		entries = append(entries, protection.Entry{Domain: true, Value: target.Site})
	}
	require.NoError(b, p.Update(p.Configuration().Revision, []protection.List{{ID: "snapshot", Name: "Snapshot", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, p.Configuration().Rules))
	return p
}

func realCatalogCapturedPolicy(b testing.TB, root string) protection.RecoveryPolicy {
	b.Helper()
	policyPath := os.Getenv("DELVER_ORIGIN_REPLAY_POLICY")
	if policyPath == "" {
		policyPath = filepath.Join(root, "benchmark-protection-policy.json")
	}
	raw, e := os.ReadFile(policyPath)
	require.NoError(b, e)
	var captured protection.RecoveryPolicy
	require.NoError(b, json.Unmarshal(raw, &captured))
	require.NoError(b, captured.Validate())
	return captured
}

func realCatalogParameters(b testing.TB, root string) StoreParams {
	b.Helper()
	path := filepath.Join(root, "frontier-parameters.json")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		path = filepath.Join(root, "capture3/frontier-parameters.json")
	}
	raw, err := os.ReadFile(path)
	require.NoError(b, err)
	var params StoreParams
	require.NoError(b, json.Unmarshal(raw, &params))
	return params
}

// Explicit preparation benchmark: invoke with -benchtime=1x. It does not emit
// performance acceptance evidence. It keeps all legacy namespaces and cold
// history in every fixture; the new indexes are an additional shadow view.
func BenchmarkPrepareOriginCatalogReal(b *testing.B) {
	if b.N != 1 {
		b.Fatal("fixture preparation requires -benchtime=1x")
	}
	root := realCatalogRoot(b)
	fixtures := filepath.Join(root, "catalog-fixtures")
	_, e := os.Stat(fixtures)
	require.True(b, os.IsNotExist(e), "new fixture directory required")
	require.NoError(b, os.Mkdir(fixtures, 0700))
	params := realCatalogParameters(b, root)
	policy := realCatalogPolicy(b, root)
	for _, layout := range []string{"current", "compact", "origin"} {
		source := filepath.Join(root, "replay-input/frontier")
		target := filepath.Join(fixtures, layout)
		lock, e := os.Open(source)
		require.NoError(b, e)
		require.NoError(b, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
		require.NoError(b, os.Mkdir(target, 0700))
		// Recomputable fixture setup, not an application acknowledgment. All
		// measured database mutations retain synchronous durability.
		copy := exec.Command("cp", "-a", "--reflink=auto", source+"/.", target)
		e = copy.Run()
		require.NoError(b, lock.Close())
		require.NoError(b, e)
		if layout == "current" {
			continue
		}
		db, e := badger.Open(frontierOptions(target, params.CacheBudgetMB))
		require.NoError(b, e)
		model := &originCatalogModel{db: db, compactOnly: layout == "compact", policy: policy}
		input, e := os.Open(filepath.Join(root, "primary-candidates.jsonl"))
		require.NoError(b, e)
		decoder := json.NewDecoder(input)
		rows := make([]Candidate, 0, 128)
		trapped := map[string]bool{}
		var count, suppressed int64
		flush := func() {
			if len(rows) > 0 {
				require.NoError(b, db.Update(func(tx *badger.Txn) error { return model.putBatch(tx, rows, time.Now().UnixNano()) }))
				rows = rows[:0]
			}
		}
		for {
			var row ReplayPrimaryRecord
			e := decoder.Decode(&row)
			if e == io.EOF {
				break
			}
			require.NoError(b, e)
			// The production policy can gain blocks after capture. Preserve the
			// verified physical input, but never index newly blocked work into
			// a shadow scheduling directory. The baseline applies the same
			// current policy before returning candidates.
			if e := policy.Check(row.Candidate.Request.URI); errors.Is(e, protection.ErrBlocked) {
				suppressed++
				continue
			} else {
				require.NoError(b, e)
			}
			rows = append(rows, row.Candidate)
			count++
			if row.TrapExcluded && catalogPending(row.Candidate) {
				u, e := url.Parse(row.Candidate.Request.URI)
				require.NoError(b, e)
				trapped[u.Scheme+"://"+u.Host] = true
			}
			if len(rows) == 128 {
				flush()
			}
		}
		flush()
		require.NoError(b, input.Close())
		for origin := range trapped {
			require.NoError(b, db.Update(func(tx *badger.Txn) error { return model.cool(tx, origin, math.MaxInt64, time.Now().UnixNano()) }))
		}
		require.NoError(b, db.Close())
		proof, _ := json.Marshal(map[string]interface{}{"layout": layout, "records": count, "policy_suppressed": suppressed, "all_legacy_namespaces_retained": true, "trap_origins": len(trapped)})
		require.NoError(b, os.WriteFile(filepath.Join(fixtures, layout+"-prepared.json"), proof, 0600))
	}
	require.NoError(b, os.WriteFile(filepath.Join(fixtures, "complete"), []byte("selection-only shadow fixtures\n"), 0600))
}

func legacyFreshReplayWindow(s *Store, ready func(message.FetcherRequest) (bool, error), wanted int) ([]Candidate, int, error) {
	cursor := ScanCursor{Done: [3]bool{true, true, false}, RepeatedDone: true}
	rows := []Candidate{}
	inspected := 0
	for {
		page, e := s.ScanPublicationCandidates(context.Background(), "host_diverse", cursor, 4096, ready)
		if e != nil {
			return nil, inspected, e
		}
		rows = append(rows, page.Candidates...)
		inspected += page.Inspected
		if len(rows) >= wanted || page.Complete {
			break
		}
		cursor = page.Cursor
	}
	if len(rows) > wanted {
		rows = rows[:wanted]
	}
	return rows, inspected, nil
}

// Selection attribution is read-only for every layout. Opening the ordinary
// mutable constructor would allow background compaction to change the captured
// version pressure between paired observations. Full publication benchmarks
// separately retain normal mutable stores and synchronous durability.
func openRealSelectionBaseline(b *testing.B, p StoreParams, policy *protection.Policy) *Store {
	b.Helper()
	db, err := badger.Open(frontierOptions(p.Path, p.CacheBudgetMB).WithReadOnly(true))
	require.NoError(b, err)
	s := &Store{db: db, params: p, policy: policy, RewardPolicy: HTMLReward{}}
	var routing RepeatedRouting
	var step uint64
	require.NoError(b, db.View(func(tx *badger.Txn) error {
		if err := repeatedRead(tx, "repeated/routing", &routing); err != nil {
			return err
		}
		return repeatedRead(tx, "repeated/dispatch_step", &step)
	}))
	s.hasRepeated.Store(routing.Format != 0 || s.repeatedSettings().Mode != "off")
	s.repeatedScanStep.Store(step)
	require.NoError(b, s.rebuildSchedulingSpans(context.Background()))
	return s
}

// Selection-only attribution on the captured state. Full pipeline and live
// acceptance remain separate gates; no fixture makes a destination request.
func BenchmarkOriginCatalogRealSelection(b *testing.B) {
	root := realCatalogRoot(b)
	fixtures := filepath.Join(root, "catalog-fixtures")
	_, e := os.Stat(filepath.Join(fixtures, "complete"))
	require.NoError(b, e, "prepare real-data fixtures first")
	policy := realCatalogPolicy(b, root)
	params := realCatalogParameters(b, root)
	// Compute deterministic site availability from the authoritative stream.
	input, e := os.Open(filepath.Join(root, "primary-candidates.jsonl"))
	require.NoError(b, e)
	decoder := json.NewDecoder(input)
	sites := map[string]bool{}
	for {
		var row ReplayPrimaryRecord
		e := decoder.Decode(&row)
		if e == io.EOF {
			break
		}
		require.NoError(b, e)
		c := row.Candidate
		if catalogPending(c) && !c.Repeated && c.Request.Attempt == 0 && !row.TrapExcluded {
			sites[site.Key(c.Request.URI)] = true
		}
	}
	require.NoError(b, input.Close())
	ordered := make([]string, 0, len(sites))
	for key := range sites {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	require.GreaterOrEqual(b, len(ordered), 24)
	busy := map[string]bool{}
	for _, key := range ordered[:max(0, len(ordered)-32)] {
		busy[key] = true
	}
	for _, scenario := range []string{"all_ready", "busy_prefix"} {
		b.Run(scenario, func(b *testing.B) {
			ready := func(origin string) bool { return scenario != "busy_prefix" || !busy[site.Key(origin)] }
			for _, layout := range []string{"current", "compact", "origin", "workbench"} {
				b.Run(layout, func(b *testing.B) {
					fixture := layout
					if layout == "workbench" {
						fixture = "origin"
					}
					var store *Store
					var model *originCatalogModel
					var db *badger.DB
					if layout == "current" {
						p := params
						p.Path = filepath.Join(fixtures, fixture)
						store = openRealSelectionBaseline(b, p, policy)
						b.Cleanup(func() { require.NoError(b, store.Close()) })
					} else {
						db, e = badger.Open(frontierOptions(filepath.Join(fixtures, fixture), params.CacheBudgetMB).WithReadOnly(true))
						require.NoError(b, e)
						b.Cleanup(func() { require.NoError(b, db.Close()) })
						model = &originCatalogModel{db: db, compactOnly: layout == "compact", policy: policy}
						if layout == "workbench" {
							model.workbench = &catalogWorkbench{}
						}
					}
					query := func() ([]Candidate, int, error) {
						if store != nil {
							return legacyFreshReplayWindow(store, func(r message.FetcherRequest) (bool, error) { return ready(r.URI), nil }, 24)
						}
						return model.candidates(context.Background(), "host_diverse", 0, time.Now().UnixNano(), 24, 100000, ready)
					}
					rows, _, e := query()
					require.NoError(b, e)
					require.Len(b, rows, 24)
					encoded, e := json.Marshal(rows)
					require.NoError(b, e)
					policyRaw, e := json.Marshal(realCatalogCapturedPolicy(b, root))
					require.NoError(b, e)
					proof := struct{ Selection, Policy string }{fmt.Sprintf("%x", sha256.Sum256(encoded)), fmt.Sprintf("%x", sha256.Sum256(policyRaw))}
					proofPath := filepath.Join(fixtures, scenario+"-selection-proof.json")
					if layout == "current" {
						raw, e := json.Marshal(proof)
						require.NoError(b, e)
						require.NoError(b, os.WriteFile(proofPath, raw, 0600))
					} else {
						var expected struct{ Selection, Policy string }
						raw, e := os.ReadFile(proofPath)
						require.NoError(b, e, "run the current-selector case first to prepare its ordered metadata proof")
						require.NoError(b, json.Unmarshal(raw, &expected))
						require.Equal(b, expected, proof, "ordered metadata must match the actual retained selector before timing")
					}
					runtime.GC()
					for warm := 0; warm < 3; warm++ {
						_, _, err := query()
						require.NoError(b, err)
					}
					runtime.GC()
					b.ReportAllocs()
					b.ResetTimer()
					inspected := 0
					for n := 0; n < b.N; n++ {
						rows, count, e := query()
						require.NoError(b, e)
						require.Len(b, rows, 24)
						inspected += count
					}
					b.StopTimer()
					b.ReportMetric(float64(inspected)/float64(b.N), "keys/query")
				})
			}
		})
	}
}
