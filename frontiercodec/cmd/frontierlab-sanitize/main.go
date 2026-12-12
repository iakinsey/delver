// frontierlab-sanitize advances enforcement on a CLOSED experimental clone.
// It never contacts destinations or accepts a production workspace path.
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
)

func read(path string, v interface{}) error {
	raw, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(raw, v)
}
func isolated(path string) (string, error) {
	p, e := filepath.EvalSymlinks(path)
	if e != nil {
		return "", e
	}
	if !strings.HasPrefix(p, "/var/lib/delver-experiments/") {
		return "", errors.New("isolated experiment path required")
	}
	return p, nil
}
func run() (err error) {
	baselinePolicy := flag.String("baseline-policy", "", "previous fully verified destination policy; requires exact snapshot proof")
	baselineProof := flag.String("baseline-proof", "", "verified closed snapshot binding the baseline policy")
	frontierOnly := flag.Bool("frontier-only", false, "operate only on native frontier and detector owners; queue proof must be composed separately")
	requestsOnly := flag.Bool("requests-only", false, "operate only on the closed request owner; not a complete frontier verification")
	verifyOnly := flag.Bool("verify-only", false, "verify closed owners without running the deletion pass")
	nativeDetector := flag.Bool("native-detector", false, "use the isolated native detector worker adapter")
	urlStateOnly := flag.Bool("url-state-only", false, "URL/staging/retry and request owners only; detector evidence requires a separate current-policy proof")
	workspace := flag.String("workspace", "", "closed isolated workspace")
	runPath := flag.String("run", "", "closed isolated run directory")
	policyPath := flag.String("destinations", "", "current protection export")
	fpPath := flag.String("frontier-parameters", "", "captured frontier parameters")
	qpPath := flag.String("queue-parameters", "", "captured queue parameters")
	queuePath := flag.String("queue", "", "isolated request queue path")
	flag.Parse()
	if *frontierOnly && *requestsOnly {
		return errors.New("frontier-only and requests-only scopes are mutually exclusive")
	}
	if *urlStateOnly && *requestsOnly {
		return errors.New("URL-state and requests-only scopes are mutually exclusive")
	}
	for _, p := range []*string{workspace, runPath, queuePath} {
		*p, err = isolated(*p)
		if err != nil {
			return err
		}
	}
	rel, err := filepath.Rel(*workspace, *runPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return errors.New("run must belong to isolated workspace")
	}
	var destinations protection.RecoveryPolicy
	var fp frontier.StoreParams
	var qp queue.CrawlQueueParams
	for _, v := range []struct {
		path  string
		value interface{}
	}{{*policyPath, &destinations}, {*fpPath, &fp}, {*qpPath, &qp}} {
		if err = read(v.path, v.value); err != nil {
			return err
		}
	}
	if err = destinations.Validate(); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	matcher := protection.NewMatcher(destinations.Entries, destinations.Targets)
	if (*baselinePolicy == "") != (*baselineProof == "") {
		return errors.New("baseline policy and proof must be supplied together")
	}
	if *baselinePolicy != "" {
		matcher, err = verifiedDeltaMatcher(ctx, *workspace, *baselinePolicy, *baselineProof, destinations)
		if err != nil {
			return err
		}
	}
	p, err := protection.Open(filepath.Join(*workspace, "protection.sqlite"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.Close()) }()
	if err = p.RefreshReplayDestinations(destinations); err != nil {
		return err
	}
	started := time.Now()
	var scanned atomic.Int64
	var currentPhase atomic.Value
	currentPhase.Store("opening")
	var lastReport atomic.Int64
	phase := func(name string) {
		currentPhase.Store(name)
		json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": name, "records_scanned": scanned.Load(), "elapsed_s": time.Since(started).Seconds()})
	}
	ctx = protection.WithCleanupReporter(ctx, func(n int64) {
		scanned.Add(n)
		now := time.Now().UnixNano()
		previous := lastReport.Load()
		if now-previous > int64(5*time.Second) && lastReport.CompareAndSwap(previous, now) {
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": currentPhase.Load(), "records_scanned": scanned.Load(), "elapsed_s": time.Since(started).Seconds()})
		}
	})
	if !*requestsOnly {
		fp.Path = filepath.Join(*runPath, "frontier")
		fp.CacheBudgetMB = 32
		evidence, err := frontier.OpenStore(fp)
		if err != nil {
			return err
		}
		evidence.SetProtection(p)
		native, err := lab.Open(fp.Path + ".shards")
		if err != nil {
			return errors.Join(err, evidence.Close())
		}
		constructor := lab.NewWorkerStore
		if *nativeDetector {
			constructor = lab.NewNativeDetectorWorkerStore
		}
		store, err := constructor(ctx, native, fp, p, evidence)
		if err != nil {
			return errors.Join(err, evidence.Close(), native.Close())
		}
		defer func() { err = errors.Join(err, store.Close()) }()
		purge, verify := store.PurgeMatching, store.VerifyNoMatches
		if *urlStateOnly {
			purge, verify = store.PurgeURLState, store.VerifyURLState
		}
		if !*verifyOnly {
			if *urlStateOnly {
				phase("purging_native_url_state")
			} else {
				phase("purging_native_and_evidence")
			}
			if err = purge(ctx, matcher.Matches); err != nil {
				return err
			}
		}
		if *urlStateOnly {
			phase("verifying_native_url_state")
		} else {
			phase("verifying_native_and_evidence")
		}
		if err = verify(ctx, matcher.Matches); err != nil {
			return err
		}
	}
	if *frontierOnly {
		return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "policy": destinations.Digest, "elapsed_s": time.Since(started).Seconds(), "scope": "native frontier and detector owners only; queue and workspace proofs require separate composition", "frontier_only": true, "verify_only": *verifyOnly})
	}
	qp.Path = *queuePath
	q, err := queue.NewCrawlQueue(qp)
	if err != nil {
		return err
	}
	owned, ok := q.(interface {
		SetProtection(*protection.Policy)
		PurgeMatching(context.Context, func(string) bool) error
		VerifyNoMatches(context.Context, func(string) bool) error
		Close() error
	})
	if !ok {
		return errors.New("native queue cleanup support required")
	}
	defer func() { err = errors.Join(err, owned.Close()) }()
	owned.SetProtection(p)
	if !*verifyOnly {
		phase("purging_requests")
		if err = owned.PurgeMatching(ctx, matcher.Matches); err != nil {
			return err
		}
	}
	phase("verifying_requests")
	if err = owned.VerifyNoMatches(ctx, matcher.Matches); err != nil {
		return err
	}
	phase("verified")
	scope := "native/evidence/request owners; workspace configuration and external copies require separate verification"
	if *requestsOnly {
		scope = "request owner only; not a complete frontier verification"
	}
	if *urlStateOnly {
		scope = "URL/staging/retry and request owners only; detector, configuration, reports and external copies require separate verification"
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "policy": destinations.Digest, "elapsed_s": time.Since(started).Seconds(), "scope": scope, "composed_baseline": *baselinePolicy != "", "requests_only": *requestsOnly, "url_state_only": *urlStateOnly, "verify_only": *verifyOnly})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
