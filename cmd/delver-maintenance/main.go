package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/recovery"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	mode := flag.String("mode", "inventory", "inventory, sanitize-copy, prepare-text-copy, or remove-text-copy")
	path := flag.String("copy", "", "explicit offline recovery copy path")
	format := flag.String("format", "", "jsonl, report-sqlite, sqlite-gzip, or tar")
	policyPath := flag.String("policy", "", "downloaded recovery policy JSON")
	paramsPath := flag.String("frontier-parameters", "", "retained frontier StoreParams JSON for frontier archives")
	apply := flag.Bool("apply", false, "replace the verified offline copy after sanitizing")
	retentionSpec := flag.String("retention-spec", "", "captured retention copy settings JSON")
	evidencePath := flag.String("evidence", "", "private metadata-only comparison SQLite path")
	preparationPath := flag.String("preparation", "", "copy preparation proof JSON")
	gatePath := flag.String("gate", "", "complete current-run and copy comparison gate JSON")
	destination := flag.String("destination", "", "new local database directory for restore-frontier-replay")
	dataset := flag.String("dataset", "frontier", "frontier, requests, or source_progress for replay export")
	replayParameters := flag.String("replay-parameters", "", "original resource parameters for isolated replay cleanup")
	replayTimeout := flag.Duration("replay-timeout", 9*time.Minute, "deadline for isolated replay export or cleanup")
	snapshotProof := flag.String("snapshot-proof", "", "captured snapshot proof for independent verification")
	cohortChunks := flag.Int("cohort-chunks", 1024, "maximum staged receipt chunks for a runnable experimental cohort")
	cohortAfter := flag.String("cohort-after", "", "exclusive staged seek cursor")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if *path == "" {
		fmt.Fprintln(os.Stderr, "-copy is required")
		os.Exit(2)
	}
	if *mode == "export-repeated-maintenance" || *mode == "export-repeated-summaries" {
		var policy protection.RecoveryPolicy
		if *policyPath == "" {
			fmt.Fprintln(os.Stderr, "current recovery policy required")
			os.Exit(2)
		}
		if err := readJSON(*policyPath, &policy); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var proof frontier.RepeatedProjectionCapture
		var err error
		if *mode == "export-repeated-summaries" {
			proof, err = frontier.ExportOfflineRepeatedSummaries(ctx, *path, 64, policy, os.Stdout)
		} else {
			proof, err = frontier.ExportOfflineRepeatedProjection(ctx, *path, 128, policy, os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stderr).Encode(proof)
		return
	}
	if *mode == "export-replay-ledger" || *mode == "export-replay-families" || *mode == "export-replay-origins" || *mode == "export-replay-staged" {
		var parameters frontier.StoreParams
		var rules protection.RecoveryPolicy
		if *policyPath == "" || *replayParameters == "" {
			fmt.Fprintln(os.Stderr, "policy and original frontier parameters required")
			os.Exit(2)
		}
		if err := readJSON(*policyPath, &rules); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := rules.Validate(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := readJSON(*replayParameters, &parameters); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		parameters.Path = *path
		store, err := frontier.OpenStore(parameters)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var count int64
		match := protection.NewMatcher(rules.Entries, rules.Targets).Matches
		var cohort frontier.ReplayStagedCohort
		if *mode == "export-replay-ledger" {
			var ledger frontier.ReplayLedger
			ledger, err = store.ReplayAllocationLedger(ctx)
			if err == nil {
				err = json.NewEncoder(os.Stdout).Encode(ledger)
				count = 1
			}
		} else if *mode == "export-replay-staged" {
			if *replayTimeout <= 0 {
				err = fmt.Errorf("positive replay timeout required")
			} else {
				bounded, stop := context.WithTimeout(ctx, *replayTimeout)
				cohort, err = store.ReplayStagedCohort(bounded, os.Stdout, *cohortAfter, *cohortChunks, match)
				stop()
			}
			count = cohort.Records
		} else if *mode == "export-replay-origins" {
			count, err = store.ReplayOrigins(ctx, os.Stdout, match)
		} else {
			count, err = store.ReplayFamilies(ctx, os.Stdout, match)
		}
		ce := store.Close()
		if err == nil {
			err = ce
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		summary := map[string]interface{}{"complete": true, "records": count, "dataset": *mode, "policy": rules.Digest}
		if *mode == "export-replay-ledger" {
			summary["ledger"] = true
		} else if *mode == "export-replay-families" {
			summary["families"] = count
		} else if *mode == "export-replay-origins" {
			summary["origins"] = count
		} else {
			summary["cohort"] = cohort
		}
		json.NewEncoder(os.Stderr).Encode(summary)
		return
	}
	if *mode == "export-primary-candidates" || *mode == "export-protected-primary-cohort" {
		var policy protection.RecoveryPolicy
		if *policyPath == "" {
			fmt.Fprintln(os.Stderr, "primary census requires -policy")
			os.Exit(2)
		}
		if e := readJSON(*policyPath, &policy); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		if e := policy.Validate(); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		matcher := protection.NewMatcher(policy.Entries, policy.Targets)
		if *replayParameters == "" {
			fmt.Fprintln(os.Stderr, "captured resource parameters required")
			os.Exit(2)
		}
		var params frontier.StoreParams
		if e := readJSON(*replayParameters, &params); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		params.Path = *path
		store, e := frontier.OpenStore(params)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		last := time.Now()
		progress := func(n int64) {
			if time.Since(last) >= 2*time.Second {
				json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"records": n})
				last = time.Now()
			}
		}
		var result frontier.ReplayPrimaryCensus
		if *mode == "export-protected-primary-cohort" {
			result, e = store.ReplayProtectedPrimaryCohort(ctx, os.Stdout, progress, matcher.Matches)
		} else {
			result, e = store.ReplayPrimaryCandidates(ctx, os.Stdout, progress, matcher.Matches)
		}
		ce := store.Close()
		if e == nil {
			e = ce
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stderr).Encode(result)
		return
	}
	if *mode == "audit-replay-metadata" {
		var policies []protection.RecoveryPolicy
		if *policyPath != "" {
			var policy protection.RecoveryPolicy
			if e := readJSON(*policyPath, &policy); e != nil {
				fmt.Fprintln(os.Stderr, e)
				os.Exit(1)
			}
			policies = append(policies, policy)
		}
		last := time.Now()
		result, e := recovery.AuditReplayMetadata(ctx, *path, *dataset, func(n int64) {
			if time.Since(last) >= 2*time.Second {
				json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"records": n})
				last = time.Now()
			}
		}, policies...)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(result)
		return
	}
	if *mode == "verify-replay-snapshot" {
		var proof recovery.ReplaySnapshot
		if *snapshotProof == "" {
			fmt.Fprintln(os.Stderr, "snapshot proof required")
			os.Exit(2)
		}
		if e := readJSON(*snapshotProof, &proof); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		fingerprint, e := recovery.VerifyReplaySnapshotFingerprint(ctx, *path, proof)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"verified": true, "fingerprint": fingerprint})
		return
	}
	if *mode == "snapshot-replay-database" {
		if *destination == "" {
			fmt.Fprintln(os.Stderr, "snapshot requires -destination")
			os.Exit(2)
		}
		deadline, done := context.WithTimeout(ctx, 8*time.Minute)
		defer done()
		result, e := recovery.SnapshotReplayDatabase(deadline, *path, *destination)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(result)
		return
	}
	if *mode == "export-frontier-replay" {
		var policy protection.RecoveryPolicy
		if *policyPath == "" {
			fmt.Fprintln(os.Stderr, "replay export requires -policy")
			os.Exit(2)
		}
		if e := readJSON(*policyPath, &policy); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		deadline, done := context.WithTimeout(ctx, *replayTimeout)
		defer done()
		result, e := recovery.ExportReplayDatabase(deadline, *path, *dataset, os.Stdout, policy)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stderr).Encode(result)
		return
	}
	if *mode == "sanitize-replay-database" {
		if *policyPath == "" || *replayParameters == "" {
			fmt.Fprintln(os.Stderr, "cleanup requires -policy and -replay-parameters")
			os.Exit(2)
		}
		var policy protection.RecoveryPolicy
		if e := readJSON(*policyPath, &policy); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		raw, e := os.ReadFile(*replayParameters)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		deadline, done := context.WithTimeout(ctx, *replayTimeout)
		defer done()
		var scanned int64
		last := time.Now()
		deadline = protection.WithCleanupReporter(deadline, func(n int64) {
			scanned += n
			if time.Since(last) >= 2*time.Second {
				json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "protection_projection", "scanned": scanned})
				last = time.Now()
			}
		})
		result, e := recovery.SanitizeReplayDatabaseChecked(deadline, *path, *dataset, raw, policy, func(n int64) {
			if time.Since(last) >= 2*time.Second {
				json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "verified_metadata_census", "records": n})
				last = time.Now()
			}
		})
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"sanitized": true, "dataset": *dataset, "policy": policy.Digest, "audit": result})
		return
	}
	if *mode == "restore-frontier-replay" {
		if *destination == "" {
			fmt.Fprintln(os.Stderr, "replay restore requires -destination")
			os.Exit(2)
		}
		f, e := os.Open(*path)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		defer f.Close()
		result, e := recovery.RestoreFrontierReplay(ctx, *destination, f)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(result)
		return
	}
	if *mode == "prepare-text-copy" || *mode == "remove-text-copy" {
		if *retentionSpec == "" || *evidencePath == "" || *format == "" {
			fmt.Fprintln(os.Stderr, "text-copy modes require -retention-spec, -evidence and -format")
			os.Exit(2)
		}
		var spec content.CopySpec
		if e := readJSON(*retentionSpec, &spec); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		var result content.CopyProof
		var e error
		if *mode == "prepare-text-copy" {
			result, e = recovery.PrepareTextCopy(ctx, *path, *format, *evidencePath, spec)
		} else {
			if !*apply || *preparationPath == "" || *gatePath == "" {
				fmt.Fprintln(os.Stderr, "remove-text-copy requires -apply, -preparation and -gate")
				os.Exit(2)
			}
			var prepared content.CopyProof
			var gate content.CopyGate
			if e = readJSON(*preparationPath, &prepared); e != nil {
				fmt.Fprintln(os.Stderr, e)
				os.Exit(1)
			}
			if e = readJSON(*gatePath, &gate); e != nil {
				fmt.Fprintln(os.Stderr, e)
				os.Exit(1)
			}
			result, e = recovery.RemoveTextCopy(ctx, *path, *format, *evidencePath, spec, prepared, gate)
		}
		json.NewEncoder(os.Stdout).Encode(result)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	if *mode == "inventory" {
		digest, e := recovery.FingerprintContext(ctx, *path)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"path": *path, "sha256": digest, "status": "unverified"})
		return
	}
	if *mode != "sanitize-copy" || !*apply || *policyPath == "" || *format == "" {
		fmt.Fprintln(os.Stderr, "sanitize-copy requires -apply, -format, and -policy; no live database locks are bypassed")
		os.Exit(2)
	}
	raw, e := os.ReadFile(*policyPath)
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
	var policy protection.RecoveryPolicy
	if e = json.Unmarshal(raw, &policy); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
	var params *frontier.StoreParams
	if *paramsPath != "" {
		raw, e = os.ReadFile(*paramsPath)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		params = &frontier.StoreParams{}
		if e = json.Unmarshal(raw, params); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
	}
	result, e := recovery.Sanitize(ctx, *path, *format, policy, params)
	json.NewEncoder(os.Stdout).Encode(result)
	if e != nil {
		os.Exit(1)
	}
}

func readJSON(path string, target interface{}) error {
	raw, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return content.Decode(raw, target)
}
