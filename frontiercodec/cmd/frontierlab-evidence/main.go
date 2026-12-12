// Prepare an isolated, sanitized feature owner from an offline verified capture.
package main

import (
	"context"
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
	"github.com/iakinsey/delver/protection"
)

func read(path string, target interface{}) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}
func run() error {
	source := flag.String("source", "", "offline captured frontier owner")
	destination := flag.String("destination", "", "new isolated feature database")
	parameters := flag.String("parameters", "", "captured frontier parameters")
	policyPath := flag.String("policy", "", "current destination protection export")
	configurationPath := flag.String("configuration", "", "captured protection rules and inspection budget")
	deadline := flag.Duration("timeout", 20*time.Minute, "preparation deadline")
	flag.Parse()
	if *source == "" || *destination == "" || *parameters == "" || *policyPath == "" || *configurationPath == "" || *deadline <= 0 {
		return errors.New("source, destination, parameters, policy and protection configuration required")
	}
	resolved, err := filepath.EvalSymlinks(*source)
	if err != nil {
		return err
	}
	if resolved == "/var/lib/delver" || strings.HasPrefix(resolved, "/var/lib/delver/") {
		return errors.New("refusing production storage")
	}
	var params frontier.StoreParams
	var state protection.State
	var destinations protection.RecoveryPolicy
	if err = read(*parameters, &params); err != nil {
		return err
	}
	if err = read(*configurationPath, &state); err != nil {
		return err
	}
	if err = read(*policyPath, &destinations); err != nil {
		return err
	}
	params.Path = resolved
	policyFile := *destination + ".policy.sqlite"
	if err = protection.CreateReplayPolicy(policyFile, state, destinations); err != nil {
		return err
	}
	policy, err := protection.Open(policyFile)
	if err != nil {
		return err
	}
	defer policy.Close()
	owner, err := frontier.OpenStore(params)
	if err != nil {
		return err
	}
	defer owner.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, *deadline)
	defer stop()
	started := time.Now()
	last := started
	proof, err := owner.CloneReplayEvidence(ctx, *destination, policy, func(n int64) {
		if time.Since(last) > 5*time.Second {
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "copying_metadata", "records": n, "elapsed_s": time.Since(started).Seconds()})
			last = time.Now()
		}
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"proof": proof, "seconds": time.Since(started).Seconds(), "policy_database": policyFile})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
