package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"time"

	lab "github.com/iakinsey/delver/frontiercodec"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (err error) {
	mode := flag.String("mode", "prepare", "prepare, resume-prepare, or repair-worker-indexes: isolated fixture preparation")
	input := flag.String("input", "", "owner-exported primary metadata JSONL")
	proofPath := flag.String("proof", "", "verified projection proof")
	policy := flag.String("policy-digest", "", "current enforced destination digest")
	output := flag.String("output", "", "new isolated database root")
	engine := flag.String("engine", "badger", "badger, pebble, or sqlite")
	shards := flag.Int("shards", 1, "1, 2, 4, or 8 independent physical shards")
	budget := flag.Int64("budget-mib", 64, "total cache/memtable budget, shared across shards")
	workerIndexes := flag.Bool("worker-indexes", false, "prepare native worker counters and recovery directories")
	originsPath := flag.String("origins", "", "owner-exported origin readiness JSONL")
	ledgerPath := flag.String("ledger", "", "owner-exported allocation ledger JSON")
	policyPath := flag.String("destination-policy", "", "current destination protection export")
	stagedInput := flag.String("staged-input", "", "owner-exported staged metadata for discovery-audit")
	flag.Parse()
	if *mode == "discovery-audit" {
		if *input == "" || *stagedInput == "" || *policyPath == "" {
			return errors.New("primary input, staged input, and destination policy required")
		}
		var policy protection.RecoveryPolicy
		raw, err := os.ReadFile(*policyPath)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &policy); err != nil {
			return err
		}
		primary, err := os.Open(*input)
		if err != nil {
			return err
		}
		defer primary.Close()
		staged, err := os.Open(*stagedInput)
		if err != nil {
			return err
		}
		defer staged.Close()
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// Empty exclusion fingerprint intentionally leaves excluded records out
		// of the neutral class; their configuration-specific check is separate.
		result, err := lab.AuditDiscoveryWork(ctx, staged, primary, policy, "")
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	if *workerIndexes && (*engine == "sqlite" || *originsPath == "" || *ledgerPath == "" || *policyPath == "") {
		return errors.New("worker preparation requires a KV engine, origin/ledger exports and destination policy")
	}
	if *mode != "prepare" && *mode != "resume-prepare" && *mode != "repair-worker-indexes" {
		return errors.New("unsupported laboratory operation")
	}
	if *mode == "repair-worker-indexes" && !*workerIndexes {
		return errors.New("worker-index repair requires worker preparation inputs")
	}
	if *input == "" || *output == "" || *proofPath == "" || *policy == "" {
		return errors.New("input, output, proof, and current policy digest are required")
	}
	var proof struct {
		Verified  bool   `json:"verified"`
		Input     string `json:"input_sha256"`
		Capture   string `json:"capture_sha256"`
		Policy    string `json:"policy_digest"`
		MaximumID uint64 `json:"maximum_id"`
	}
	raw, err := os.ReadFile(*proofPath)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &proof); err != nil {
		return err
	}
	if !proof.Verified || proof.Policy != *policy {
		return errors.New("unverified projection or stale protection policy")
	}
	f, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != proof.Input {
		return errors.New("projection checksum mismatch")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	m, err := lab.NewManifest(*engine, proof.Capture, *shards, *budget<<20)
	if err != nil {
		return err
	}
	if err = m.SetImportedIDCeiling(proof.MaximumID); err != nil {
		return err
	}
	var store *lab.Lab
	if *mode != "prepare" {
		var existing lab.Manifest
		raw, err = os.ReadFile(filepath.Join(*output, "manifest.json"))
		if err == nil {
			err = json.Unmarshal(raw, &existing)
		}
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(existing, m) {
			return errors.New("preparation manifest differs from verified input")
		}
		store, err = lab.Open(*output)
	} else {
		store, err = lab.Create(*output, m)
	}
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := store.Close(); err == nil {
			err = closeErr
		}
	}()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	for _, owner := range m.Owners {
		if err = store.WithOwner(owner, func(e lab.Engine) error {
			if *mode != "prepare" {
				if _, err := e.Get(ctx, []byte("native/migration-ledger")); err == nil && *mode != "repair-worker-indexes" {
					return errors.New("completed worker fixture cannot be reimported")
				} else if err != nil && !errors.Is(err, lab.ErrNotFound) {
					return err
				}
				if _, ok := e.(*lab.SQLite); ok {
					return errors.New("normalized SQLite preparation resume is not implemented")
				}
			}
			if s, ok := e.(*lab.SQLite); ok {
				return s.PrepareNormalized(ctx)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	started := time.Now()
	last := started
	count := int64(0)
	active := int64(0)
	// Bound each physical transaction to 128 rows. A global 128-row import
	// buffer would split uniform input into tiny transactions as shards grow.
	// This is offline preparation, not publication or a batching timer.
	batch := make([]lab.Pending, 0, 128*len(m.Owners))
	flush := func() error {
		var wait sync.WaitGroup
		failures := make(chan error, len(m.Owners))
		for _, owner := range m.Owners {
			var group []lab.Pending
			for _, row := range batch {
				target, e := m.RouteCanonicalSite(row.Site)
				if e != nil {
					return e
				}
				if target == owner {
					group = append(group, row)
				}
			}
			if len(group) == 0 {
				continue
			}

			wait.Add(1)
			go func(owner lab.Owner, group []lab.Pending) {
				defer wait.Done()
				failures <- store.WithOwner(owner, func(e lab.Engine) error {
					if *mode != "prepare" {
						remaining := make([]lab.Pending, 0, len(group))
						for _, row := range group {
							old, err := lab.LoadPending(ctx, e, row.ID)
							if errors.Is(err, lab.ErrNotFound) {
								if *mode == "repair-worker-indexes" {
									return errors.New("worker-index repair cannot restore missing primary state")
								}
								remaining = append(remaining, row)
							} else if err != nil {
								return err
							} else if !reflect.DeepEqual(old, row) {
								return errors.New("interrupted fixture changed; refusing to overwrite it")
							}
						}
						group = remaining
					}
					for start := 0; start < len(group); start += 128 {
						rows := group[start:min(start+128, len(group))]
						var err error
						if s, ok := e.(*lab.SQLite); ok {
							err = s.ApplyNormalized(ctx, rows)
						} else {
							err = (lab.HotCold{Engine: e}).Apply(ctx, rows)
						}
						if err != nil {
							return err
						}
					}
					return nil
				})
			}(owner, group)
		}
		wait.Wait()
		close(failures)
		var joined []error
		for err := range failures {
			if err != nil {
				joined = append(joined, err)
			}
		}
		if len(joined) > 0 {
			return errors.Join(joined...)
		}
		batch = batch[:0]
		return nil
	}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		if err = ctx.Err(); err != nil {
			return err
		}
		row, e := lab.ProjectPrimary(scan.Bytes())
		if e != nil {
			return fmt.Errorf("primary record %d: %w", count+1, e)
		}
		if uint64(row.ID) >= m.AllocationBase {
			return errors.New("captured ID exceeds verified migration allocation floor")
		}
		batch = append(batch, row)
		count++
		if row.Queued {
			active++
		}
		if len(batch) == cap(batch) {
			if err = flush(); err != nil {
				return err
			}
		}
		if time.Since(last) >= 2*time.Second {
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"records": count, "pending": active, "elapsed_s": time.Since(started).Seconds()})
			last = time.Now()
		}
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if err = flush(); err != nil {
		return err
	}
	if *workerIndexes {
		if *engine == "sqlite" {
			return errors.New("normalized SQLite worker integration is not implemented")
		}
		if *originsPath == "" || *ledgerPath == "" || *policyPath == "" {
			return errors.New("worker preparation requires origin, ledger and current-policy exports")
		}
		var destinations protection.RecoveryPolicy
		raw, err := os.ReadFile(*policyPath)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &destinations); err != nil {
			return err
		}
		if err = destinations.Validate(); err != nil {
			return err
		}
		if destinations.Digest != proof.Policy {
			return errors.New("worker preparation policy differs from primary projection")
		}
		var ledger frontier.ReplayLedger
		raw, err = os.ReadFile(*ledgerPath)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &ledger); err != nil {
			return err
		}
		if ledger.Version != 1 || ledger.URLIDCeiling >= m.AllocationBase {
			return errors.New("allocation ledger exceeds prepared ID floor")
		}
		for _, owner := range m.Owners {
			if *mode == "repair-worker-indexes" {
				if err = store.ResetLegacyRecoveryIndexes(ctx, owner); err != nil {
					return err
				}
			}
			if err = store.RebuildNativeCounts(ctx, owner, func(c lab.NativeCounts) {
				if time.Since(last) > 5*time.Second {
					json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "worker_indexes", "shard": owner.Shard, "records": c.Retained})
					last = time.Now()
				}
			}); err != nil {
				return err
			}
		}
		file, err := os.Open(*originsPath)
		if err != nil {
			return err
		}
		scan := bufio.NewScanner(file)
		scan.Buffer(make([]byte, 64<<10), 2<<20)
		matcher := protection.NewMatcher(destinations.Entries, destinations.Targets)
		for scan.Scan() {
			var row frontier.ReplayOriginRecord
			if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
				file.Close()
				return err
			}
			if matcher.Matches(row.Origin + "/") {
				file.Close()
				return errors.New("blocked origin in supposedly protected capture")
			}
			err = store.ImportReplayOrigin(ctx, row, proof.Capture, func(commit func() error) error {
				if matcher.Matches(row.Origin + "/") {
					return protection.ErrBlocked
				}
				return commit()
			})
			if err != nil {
				file.Close()
				return err
			}
		}
		if err = scan.Err(); err != nil {
			file.Close()
			return err
		}
		if err = file.Close(); err != nil {
			return err
		}
		raw, err = json.Marshal(ledger)
		if err != nil {
			return err
		}
		if err = store.Commit(ctx, m.Owners[0], []lab.Mutation{{Record: lab.Record{Key: []byte("native/migration-ledger"), Value: raw}}}); err != nil {
			return err
		}
	}
	var counts []lab.NativeCounts
	if *workerIndexes {
		counts, err = store.NativeCountSnapshot(ctx)
		if err != nil {
			return err
		}
	}
	if err = store.Close(); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "engine": *engine, "shards": *shards, "records": count, "pending": active, "elapsed_s": time.Since(started).Seconds(), "worker_indexes": *workerIndexes, "native_counts": counts, "scope": "isolated captured-state preparation; not production migration or live acceptance"})
}
