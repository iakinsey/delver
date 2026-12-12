package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// Rebuild only derived data through its ordinary owner. This is an offline
// fixture preparation step, not a substitute for production migration.
func prepareNativeReceiptCache(ctx context.Context, root, policyPath, reportPath string) (err error) {
	resolved, e := filepath.EvalSymlinks(root)
	policyResolved, pe := filepath.EvalSymlinks(policyPath)
	if e != nil || pe != nil || resolved != root || policyResolved != policyPath || !strings.HasPrefix(root, "/var/lib/delver-experiments/") || !strings.HasPrefix(policyPath, "/var/lib/delver-experiments/") {
		return errors.New("settled private fixture and copied policy required")
	}
	layout, err := next.ReadLayout(filepath.Join(root, "ownership.json"))
	if err != nil {
		return err
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, policy.Close()) }()
	info, err := os.Stat(reportPath)
	if err != nil || info.Size() == 0 || filepath.Dir(reportPath) != filepath.Dir(root) {
		return errors.Join(errors.New("existing sibling accounting ledger required"), err)
	}
	receiver, err := report.Open(reportPath, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, receiver.Close()) }()
	active, err := receiver.NativeURLAccountingActive(ctx)
	if err != nil || !active {
		return errors.Join(errors.New("fixture accounting migration must already be complete"), err)
	}
	q, err := next.OpenSpineQueue(ctx, root, next.ReadyQueueOptions{Key: root, Strategy: next.HostDiverse, MaxPending: 4096, HistoryBytes: 64 << 20, CacheBudgetMB: layout.CacheMiB, NativeURLAccounting: true, NativeSourceRouting: true, Policy: policy}, len(layout.Shards))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, q.Close()) }()
	if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
		return err
	}
	started := time.Now()
	if err = q.PrepareReceiptCache(ctx, func(shard int, rows uint64) error {
		_, e := fmt.Fprintf(os.Stderr, "receipt preparation shard=%d rows=%d\n", shard, rows)
		return e
	}); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "shards": len(layout.Shards), "elapsed_seconds": time.Since(started).Seconds(), "network_requests": 0, "derived_receipt_cache": true})
}
