package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	lab "github.com/iakinsey/delver/frontiercodec"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() (err error) {
	source := flag.String("source", "", "closed protected isolated source shard root")
	output := flag.String("output", "", "new isolated target root")
	engine := flag.String("engine", "badger", "badger, pebble, or KV-only sqlite diagnostic")
	flag.Parse()
	if *source == "" || *output == "" {
		return fmt.Errorf("closed source and new output required")
	}
	l, err := lab.Open(*source)
	if err != nil {
		return err
	}
	defer func() {
		if e := l.Close(); err == nil {
			err = e
		}
	}()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	started := time.Now()
	proofs, err := l.CloneEngine(ctx, *output, *engine)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"engine": *engine, "verified_owners": proofs, "seconds": time.Since(started).Seconds()})
}
