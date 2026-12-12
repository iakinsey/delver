package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func run() error {
	pages := flag.Bool("resident-pages", false, "prepare direct page-owner storage")
	spine := flag.Bool("native-spine", false, "prepare the retained spine implementation")
	shards := flag.Int("shards", 4, "physical fixture owners: 1, 2, 4, or 8")
	root := flag.String("root", "", "fresh private fixture directory")
	policyPath := flag.String("policy", "", "copied workspace protection database")
	projection := flag.String("projection", "", "verified protected capture projection")
	projectionHash := flag.String("projection-sha256", "", "verified input hash")
	ownersHash := flag.String("owners-sha256", "", "verified owner metadata hash")
	recordsHash := flag.String("records-sha256", "", "verified record metadata hash")
	accountingReport := flag.String("native-accounting-report", "", "optional private sibling report copy to prepare once with native URL accounting")
	checkpointLayout := flag.String("checkpoint-layout", "", "checkpoint a settled existing private native fixture")
	checkpointSHA := flag.String("checkpoint-layout-sha256", "", "verified source ownership manifest hash")
	receipts := flag.Bool("prepare-receipts", false, "rebuild the derived receipt cache in a settled private native fixture")
	flag.Parse()
	if *shards != 1 && *shards != 2 && *shards != 4 && *shards != 8 {
		return fmt.Errorf("fixture shards must be 1, 2, 4, or 8")
	}
	if *pages && *spine {
		return fmt.Errorf("select one fixture implementation")
	}
	absolute, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(absolute, "/var/lib/delver-experiments/") {
		return fmt.Errorf("isolated fixture root required")
	}
	if *accountingReport != "" {
		resolved, err := filepath.EvalSymlinks(*accountingReport)
		if err != nil {
			return err
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return err
		}
		if !*spine || filepath.Dir(resolved) != filepath.Dir(absolute) {
			return fmt.Errorf("native accounting requires a private sibling report copy and native spine")
		}
		*accountingReport = resolved
	}
	if *receipts {
		if !*spine || *pages || *projection != "" || *accountingReport == "" || *checkpointLayout != "" {
			return fmt.Errorf("receipt preparation requires only an existing private native fixture and copied policy")
		}
		return prepareNativeReceiptCache(context.Background(), absolute, *policyPath, *accountingReport)
	}
	if _, err = os.Stat(absolute); !os.IsNotExist(err) {
		return fmt.Errorf("fixture destination must not exist")
	}
	if *checkpointLayout != "" {
		if !*spine || *pages || *projection != "" || *accountingReport != "" {
			return fmt.Errorf("native checkpoint cannot also import or modify report history")
		}
		return checkpointNativeFixture(context.Background(), *checkpointLayout, *checkpointSHA, absolute)
	}
	p, err := protection.Open(*policyPath)
	if err != nil {
		return err
	}
	defer p.Close()
	spec := capture.Spec{OwnersSHA256: *ownersHash, RecordsSHA256: *recordsHash, Shards: *shards, RememberHistory: true}
	started := time.Now()
	cores, source, err := capture.LoadProjection(context.Background(), *projection, *projectionHash, spec, p.RecoveryPolicy().Digest)
	if err != nil {
		return err
	}
	options := next.ReadyQueueOptions{NativeURLAccounting: *accountingReport != "", Key: "offline-initial-fixture", Policy: p, Strategy: next.HostDiverse, MaxPending: 4096, HistoryBytes: 64 << 20, ResidentHeads: true}
	var q interface {
		Counts() (map[string]int64, error)
		Close() error
	}
	if *spine {
		q, err = next.OpenSpineCaptureQueue(context.Background(), absolute, options, cores)
	} else if *pages {
		q, err = next.OpenPagedCaptureQueue(context.Background(), absolute, options, cores)
	} else {
		q, err = next.OpenWorkbenchCaptureQueue(context.Background(), cores, absolute, options)
	}
	if err != nil {
		return err
	}
	var reportCounts *report.Counts
	if *accountingReport != "" {
		receiver, e := report.Open(*accountingReport, false)
		if e != nil {
			q.Close()
			return e
		}
		defer receiver.Close()
		if e = q.(*next.PagedQueue).BindReportProjectionContext(context.Background(), receiver); e != nil {
			q.Close()
			return e
		}
		counts, e := receiver.Counts(context.Background())
		if e != nil {
			q.Close()
			return e
		}
		reportCounts = &counts
	}
	counts, err := q.Counts()
	if err != nil {
		q.Close()
		return err
	}
	if counts["leased"] != 0 || counts["completed"] != 0 {
		q.Close()
		return fmt.Errorf("fixture mutated before publication")
	}
	if err = q.Close(); err != nil {
		return err
	}
	implementation := "legacy-workbench-control"
	if *pages {
		implementation = "resident-pages-control"
	}
	if *spine {
		implementation = "native-spine"
	}
	proof := map[string]interface{}{"implementation": implementation, "shards": *shards, "closed": true, "counts": counts, "source": source, "projection_sha256": *projectionHash, "owners_sha256": *ownersHash, "records_sha256": *recordsHash, "protection_digest": p.RecoveryPolicy().Digest, "elapsed_seconds": time.Since(started).Seconds()}
	if reportCounts != nil {
		proof["native_url_accounting"] = true
		proof["report_counts"] = reportCounts
	}
	raw, err := json.MarshalIndent(proof, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(absolute, "fixture-proof.json"), raw, 0600); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(proof)
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
