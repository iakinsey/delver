package main

// Revalidate private metadata fixtures against a new protection generation.
// Production files and running databases are never opened by this command.
import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func run() error {
	input := flag.String("input", "", "verified initial projection")
	inputHash := flag.String("input-sha256", "", "projection hash")
	owners := flag.String("owners-sha256", "", "captured owner source hash")
	records := flag.String("records-sha256", "", "captured record source hash")
	previous := flag.String("previous-digest", "", "previous verified safety generation")
	configuration := flag.String("rules", "", "current captured rule configuration")
	destinations := flag.String("destinations", "", "current recovery policy")
	families := flag.String("families", "", "optional captured report projection rows")
	familiesHash := flag.String("families-sha256", "", "captured family projection hash")
	root := flag.String("output", "", "fresh isolated directory")
	flag.Parse()
	absolute, e := filepath.Abs(*root)
	if e != nil {
		return e
	}
	if !strings.HasPrefix(absolute, "/var/lib/delver-experiments/") {
		return errors.New("isolated experiment destination required")
	}
	if _, e = os.Lstat(absolute); !os.IsNotExist(e) {
		return errors.New("fresh output directory required")
	}
	var state protection.State
	raw, e := os.ReadFile(*configuration)
	if e != nil {
		return e
	}
	if e = json.Unmarshal(raw, &state); e != nil {
		return e
	}
	var policy protection.RecoveryPolicy
	raw, e = os.ReadFile(*destinations)
	if e != nil {
		return e
	}
	if e = json.Unmarshal(raw, &policy); e != nil {
		return e
	}
	if e = policy.Validate(); e != nil {
		return e
	}
	if e = os.MkdirAll(absolute, 0700); e != nil {
		return e
	}
	policyPath := filepath.Join(absolute, "policy.sqlite")
	if e = protection.CreateReplayPolicy(policyPath, state, policy); e != nil {
		return e
	}
	replay, e := protection.Open(policyPath)
	if e != nil {
		return e
	}
	defer replay.Close()
	spec := capture.Spec{OwnersSHA256: *owners, RecordsSHA256: *records, Shards: 4, RememberHistory: true}
	output := filepath.Join(absolute, "protected.gz")
	counts, proof, e := capture.ReprotectProjection(context.Background(), *input, *inputHash, output, spec, *previous, replay)
	if e != nil {
		return e
	}
	raw, e = os.ReadFile(output)
	if e != nil {
		return e
	}
	sum := sha256.Sum256(raw)
	outputHash := hex.EncodeToString(sum[:])
	if _, _, e = capture.LoadProjection(context.Background(), output, outputHash, spec, policy.Digest); e != nil {
		return e
	}
	result := map[string]interface{}{"counts": counts, "reprotection": proof, "projection_sha256": outputHash, "rules_version": state.RulesVersion, "protection_digest": policy.Digest}
	if *families != "" {
		raw, e = os.ReadFile(*families)
		if e != nil {
			return e
		}
		sum = sha256.Sum256(raw)
		if len(raw) > 64<<20 || hex.EncodeToString(sum[:]) != *familiesHash {
			return errors.New("family projection source size/hash mismatch")
		}
		scanner := bufio.NewScanner(strings.NewReader(string(raw)))
		scanner.Buffer(make([]byte, 4096), 4<<20)
		var updates []repetition.Update
		for scanner.Scan() {
			var entry struct {
				Value repetition.Update `json:"value"`
			}
			if e = json.Unmarshal(scanner.Bytes(), &entry); e != nil {
				return e
			}
			updates = append(updates, entry.Value)
		}
		if e = scanner.Err(); e != nil {
			return e
		}
		clean, changed, e := next.SanitizeCapturedFamilies(updates, replay)
		if e != nil {
			return e
		}
		path := filepath.Join(absolute, "families.jsonl")
		f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		encoder := json.NewEncoder(f)
		for i, u := range clean {
			if e = encoder.Encode(struct {
				Key   string            `json:"key"`
				Value repetition.Update `json:"value"`
			}{fmt.Sprintf("projection/%d", i), u}); e != nil {
				f.Close()
				return e
			}
		}
		if e = f.Sync(); e != nil {
			f.Close()
			return e
		}
		if e = f.Close(); e != nil {
			return e
		}
		raw, e = os.ReadFile(path)
		if e != nil {
			return e
		}
		sum = sha256.Sum256(raw)
		result["family_projection_sha256"] = hex.EncodeToString(sum[:])
		result["family_updates_before"] = len(updates)
		result["family_updates_after"] = len(clean)
		result["family_metadata_changed"] = changed
	}
	raw, e = json.MarshalIndent(result, "", "  ")
	if e != nil {
		return e
	}
	if e = os.WriteFile(filepath.Join(absolute, "proof.json"), raw, 0600); e != nil {
		return e
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
