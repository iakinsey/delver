// Metadata-only, read-only capture verification. No crawler or HTTP client.
package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"io"
	"os"
	"strings"
	"time"
)

func run() error {
	path := flag.String("capture", "", "metadata family JSONL, optionally gzip")
	policyPath := flag.String("policy", "", "current metadata-only recovery policy JSON")
	expected := flag.String("sha256", "", "uncompressed verified capture digest")
	flag.Parse()
	if *path == "" || *policyPath == "" || len(*expected) != 64 {
		return errors.New("capture, current policy and capture SHA-256 are required")
	}
	raw, e := os.ReadFile(*policyPath)
	if e != nil {
		return e
	}
	var policy protection.RecoveryPolicy
	if e = json.Unmarshal(raw, &policy); e != nil {
		return e
	}
	if e = policy.Validate(); e != nil {
		return e
	}
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	match := func(s string) bool { return matcher.Matches(s) || matcher.MatchesDomain(s) }
	file, e := os.Open(*path)
	if e != nil {
		return e
	}
	defer file.Close()
	var source io.Reader = file
	if strings.HasSuffix(*path, ".gz") {
		z, e := gzip.NewReader(file)
		if e != nil {
			return e
		}
		defer z.Close()
		source = z
	}
	hash := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(source, hash))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	out := struct {
		Records, Repeated, Traps, Blocked, Observations, UnavailableProfiles, PreparedRecords, PreparedBytes int64
		Seconds                                                                                              float64
		SourceSHA256, Policy                                                                                 string
		ReadOnly                                                                                             bool
	}{Policy: policy.Digest, ReadOnly: true}
	started := time.Now()
	for scanner.Scan() {
		var row frontier.ReplayDetectorRecord
		if e = json.Unmarshal(scanner.Bytes(), &row); e != nil {
			return errors.New("invalid captured detector envelope")
		}
		if e = frontier.ValidateReplayDetectorRecord(row.Key, row.Value); e != nil {
			return fmt.Errorf("typed capture validation failed at record %d: %w", out.Records, e)
		}
		out.Records++
		_, changed, e := protection.SanitizeJSON(row.Value, match)
		if e != nil {
			return e
		}
		if changed {
			out.Blocked++
			continue
		}
		measurement, e := lab.VerifyLegacyFamilyConversion(context.Background(), row)
		if e != nil {
			return fmt.Errorf("conversion failed at record %d: %w", out.Records, e)
		}
		if strings.HasPrefix(row.Key, "repeated/") {
			out.Repeated++
		} else {
			out.Traps++
		}
		out.Observations += measurement.Observations
		out.UnavailableProfiles += measurement.UnavailableProfiles
		out.PreparedRecords += measurement.PreparedRecords
		out.PreparedBytes += measurement.PreparedBytes
	}
	if e = scanner.Err(); e != nil {
		return e
	}
	out.SourceSHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	if out.SourceSHA256 != *expected {
		return errors.New("capture digest mismatch")
	}
	out.Seconds = time.Since(started).Seconds()
	return json.NewEncoder(os.Stdout).Encode(out)
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
