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
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if *path == "" {
		fmt.Fprintln(os.Stderr, "-copy is required")
		os.Exit(2)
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
