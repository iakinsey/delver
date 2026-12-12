package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	lab "github.com/iakinsey/delver/frontiercodec"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	path := flag.String("path", "", "closed isolated native shard root")
	compact := flag.Bool("compact", false, "compact each owner using the supported engine API")
	flag.Parse()
	if *path == "" {
		return fmt.Errorf("closed isolated shard path required")
	}
	resolved, err := filepath.EvalSymlinks(*path)
	if err != nil {
		return err
	}
	l, err := lab.Open(resolved)
	if err != nil {
		return err
	}
	defer l.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// The manifest describes current ownership; the laboratory owner fences writes
	// if it changes. No application or competing process may own this database.
	raw, err := os.ReadFile(*path + "/manifest.json")
	if err != nil {
		return err
	}
	var m lab.Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return err
	}
	for _, owner := range m.Owners {
		err = l.WithOwner(owner, func(engine lab.Engine) error {
			p, ok := engine.(interface {
				StorageMetrics() string
				CompactStoredRange(context.Context) error
			})
			if !ok {
				return fmt.Errorf("engine has no supported compaction diagnostic")
			}
			before := p.StorageMetrics()
			started := time.Now()
			var beforeProof, afterProof lab.TransferProof
			if badger, ok := engine.(*lab.Badger); ok {
				var err error
				beforeProof, err = badger.StorageFingerprint(ctx)
				if err != nil {
					return err
				}
			}
			if *compact {
				if err := p.CompactStoredRange(ctx); err != nil {
					return err
				}
			}
			if badger, ok := engine.(*lab.Badger); ok {
				var err error
				afterProof, err = badger.StorageFingerprint(ctx)
				if err != nil {
					return err
				}
				if beforeProof != afterProof {
					return fmt.Errorf("compaction changed logical shard state")
				}
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"shard": owner.Shard, "compacted": *compact, "seconds": time.Since(started).Seconds(), "before": before, "after": p.StorageMetrics(), "before_logical": beforeProof, "after_logical": afterProof})
		})
		if err != nil {
			return err
		}
	}
	return nil
}
