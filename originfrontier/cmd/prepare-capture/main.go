package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/iakinsey/delver/originfrontier/capture"
)

func run() error {
	owners := flag.String("owners", "", "verified protected active metadata")
	records := flag.String("records", "", "verified protected retained metadata")
	ownerHash := flag.String("owners-sha256", "", "source hash")
	recordHash := flag.String("records-sha256", "", "source hash")
	digest := flag.String("protection-digest", "", "capture sanitization policy digest")
	output := flag.String("output", "", "private compact fixture destination")
	flag.Parse()
	spec := capture.Spec{Owners: *owners, Records: *records, OwnersSHA256: *ownerHash, RecordsSHA256: *recordHash, Shards: 4, RememberHistory: true}
	spec.Progress = func(c capture.Counts) {
		fmt.Fprintf(os.Stderr, "projection scanned=%d active=%d\n", c.Scanned, c.Active)
	}
	counts, err := capture.WriteProjection(context.Background(), *output, spec, *digest)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(counts)
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
