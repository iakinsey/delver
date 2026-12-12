// Offline detector conversion for a verified, isolated current-data fixture.
// This executable cannot open production storage and has no network client.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
)

type checkpoint struct {
	Source, Policy, After string
	Records               int64
	Complete              bool
}

func inside(root, path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("conversion path outside isolated root")
	}
	return resolved, nil
}
func save(path string, value checkpoint) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".detector-import-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
func run() error {
	rootFlag := flag.String("experiment-root", "", "isolated fixture root")
	sourceFlag := flag.String("source", "", "closed captured metadata frontier")
	destinationFlag := flag.String("destination", "", "prepared native shard root")
	parametersFlag := flag.String("parameters", "", "captured frontier parameters JSON")
	policyFlag := flag.String("policy", "", "isolated current protection database")
	sourceHash := flag.String("source-sha256", "", "verified capture SHA-256")
	policyHash := flag.String("policy-sha256", "", "current enforced destination digest")
	progressFlag := flag.String("progress", "", "private conversion checkpoint")
	timeout := flag.Duration("timeout", 30*time.Minute, "offline conversion deadline")
	flag.Parse()
	root, err := filepath.EvalSymlinks(*rootFlag)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(root, "/var/lib/delver-experiments/") {
		return errors.New("isolated Delver experiment root required")
	}
	if *sourceHash == "" || *policyHash == "" || *timeout <= 0 {
		return errors.New("capture, policy digests and positive deadline required")
	}
	source, err := inside(root, *sourceFlag)
	if err != nil {
		return err
	}
	destination, err := inside(root, *destinationFlag)
	if err != nil {
		return err
	}
	if source == destination || strings.HasPrefix(destination, source+string(filepath.Separator)) || strings.HasPrefix(source, destination+string(filepath.Separator)) {
		return errors.New("source and destination must be separate")
	}
	parameters, err := inside(root, *parametersFlag)
	if err != nil {
		return err
	}
	policyPath, err := inside(root, *policyFlag)
	if err != nil {
		return err
	}
	progressParent, err := inside(root, filepath.Dir(*progressFlag))
	if err != nil {
		return err
	}
	progress := filepath.Join(progressParent, filepath.Base(*progressFlag))
	if info, e := os.Lstat(progress); e == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("checkpoint cannot be a symlink")
	}
	raw, err := os.ReadFile(parameters)
	if err != nil {
		return err
	}
	var params frontier.StoreParams
	if err = json.Unmarshal(raw, &params); err != nil {
		return err
	}
	params.Path = source
	policy, err := protection.Open(policyPath)
	if err != nil {
		return err
	}
	defer policy.Close()
	destinations := policy.RecoveryPolicy()
	if destinations.Digest != *policyHash {
		return errors.New("current isolated protection digest mismatch")
	}
	matcher := protection.NewMatcher(destinations.Entries, destinations.Targets)
	target, err := lab.Open(destination)
	if err != nil {
		return err
	}
	defer target.Close()
	owner, err := frontier.OpenStore(params)
	if err != nil {
		return err
	}
	defer owner.Close()
	owner.SetProtection(policy)
	state := checkpoint{Source: *sourceHash, Policy: *policyHash}
	if raw, e := os.ReadFile(progress); e == nil {
		if err = json.Unmarshal(raw, &state); err != nil {
			return err
		}
		if state.Source != *sourceHash || state.Policy != *policyHash {
			return errors.New("conversion checkpoint source or policy changed")
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if state.Complete {
		return errors.New("conversion already complete; explicit verification required before activation")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, *timeout)
	defer stop()
	started := time.Now()
	last := started
	for {
		if policy.DestinationDigest() != state.Policy {
			return errors.New("protection changed during offline conversion")
		}
		var ordinary []frontier.ReplayDetectorRecord
		flush := func() error {
			if len(ordinary) == 0 {
				return nil
			}
			if err := target.ImportDetectorPage(ctx, state.Source, ordinary, policy); err != nil {
				return err
			}
			ordinary = nil
			return nil
		}
		page, err := owner.ReplayDetectorRecords(ctx, state.After, 128, matcher.Matches, func(row frontier.ReplayDetectorRecord) error {
			// Large family records are converted and verified one at a time.
			if strings.HasPrefix(row.Key, "trap/family/") || strings.HasPrefix(row.Key, "repeated/family/") {
				if err := flush(); err != nil {
					return err
				}
				return target.ImportDetectorPage(ctx, state.Source, []frontier.ReplayDetectorRecord{row}, policy)
			}
			ordinary = append(ordinary, row)
			return nil
		})
		if err != nil {
			return err
		}
		if err = flush(); err != nil {
			return err
		}
		state.After = page.After
		state.Records += int64(page.Records)
		state.Complete = page.Complete
		if err = save(progress, state); err != nil {
			return err
		}
		if time.Since(last) > 5*time.Second || state.Complete {
			cursor := sha256.Sum256([]byte(state.After))
			if err = json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"records": state.Records, "complete": state.Complete, "elapsed_s": time.Since(started).Seconds(), "cursor_sha256": fmt.Sprintf("%x", cursor), "policy": state.Policy, "scope": "detector conversion only; runtime activation not performed"}); err != nil {
				return err
			}
			last = time.Now()
		}
		if state.Complete {
			return nil
		}
	}
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
