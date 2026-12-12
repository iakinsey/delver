package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
)

func run() error {
	input := flag.String("input", "", "verified captured primary JSONL")
	output := flag.String("output", "", "new protected primary JSONL")
	policyPath := flag.String("policy", "", "current destination policy")
	capture := flag.String("capture-sha256", "", "verified capture logical digest")
	flag.Parse()
	if *input == "" || *output == "" || *policyPath == "" {
		return errors.New("input, output and current policy required")
	}
	decoded, err := hex.DecodeString(*capture)
	if err != nil || len(decoded) != 32 {
		return errors.New("verified capture SHA256 required")
	}
	raw, err := os.ReadFile(*policyPath)
	if err != nil {
		return err
	}
	var policy protection.RecoveryPolicy
	if err = json.Unmarshal(raw, &policy); err != nil {
		return err
	}
	if err = policy.Validate(); err != nil {
		return err
	}
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	source, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	finished := false
	defer func() {
		target.Close()
		if !finished {
			os.Remove(*output)
		}
	}()
	digest := sha256.New()
	writer := bufio.NewWriterSize(io.MultiWriter(target, digest), 256<<10)
	encoder := json.NewEncoder(writer)
	sourceDigest := sha256.New()
	scan := bufio.NewScanner(io.TeeReader(source, sourceDigest))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	var read, written, omitted, cleared int64
	var maximumID uint64
	for scan.Scan() {
		var row frontier.ReplayPrimaryRecord
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			return err
		}
		read++
		if row.ID > maximumID {
			maximumID = row.ID
		}
		original := row.Candidate.Request
		row, keep, err := frontier.ProtectReplayPrimary(row, match)
		if err != nil {
			return err
		}
		if !keep {
			omitted++
			continue
		}
		if row.ID == 0 || row.Candidate.Request.URI == "" {
			return errors.New("missing captured identity")
		}
		if original.Origin != row.Candidate.Request.Origin || original.ScopeRoot != row.Candidate.Request.ScopeRoot {
			cleared++
		}
		if err = encoder.Encode(row); err != nil {
			return err
		}
		written++
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if err = writer.Flush(); err != nil {
		return err
	}
	if err = target.Sync(); err != nil {
		return err
	}
	if err = target.Close(); err != nil {
		return err
	}
	finished = true
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"verified": true, "source_sha256": hex.EncodeToString(sourceDigest.Sum(nil)), "maximum_id": maximumID, "input_sha256": hex.EncodeToString(digest.Sum(nil)), "capture_sha256": *capture, "policy_digest": policy.Digest, "read": read, "written": written, "omitted_blocked": omitted, "cleared_references": cleared, "scope": "protected metadata projection, not complete migration"})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
