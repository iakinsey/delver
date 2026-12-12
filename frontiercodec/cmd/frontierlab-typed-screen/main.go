package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	source := flag.String("source", "", "closed read-only captured shard root")
	output := flag.String("output", "", "new isolated output root")
	policyPath := flag.String("policy", "", "isolated current protection database")
	digest := flag.String("policy-digest", "", "required destination digest")
	iterations := flag.Int("iterations", 30, "bounded mutations per shard in each paired run")
	flag.Parse()
	err := func() error {
		if *source == "" || *output == "" || *policyPath == "" || *digest == "" {
			return fmt.Errorf("source, new output, isolated policy, and digest required")
		}
		policy, e := protection.Open(*policyPath)
		if e != nil {
			return e
		}
		defer policy.Close()
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		enc := json.NewEncoder(os.Stdout)
		return lab.ScreenTypedCapturedOperations(ctx, *source, *output, policy, *digest, *iterations, func(s lab.TypedScreenSample) error { return enc.Encode(s) })
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
