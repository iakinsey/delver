// Read-only critical-operation comparison against an isolated captured owner.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func isolated(root, path string) (string, error) {
	p, e := filepath.EvalSymlinks(path)
	if e != nil {
		return "", e
	}
	p, e = filepath.Abs(p)
	if e != nil {
		return "", e
	}
	rel, e := filepath.Rel(root, p)
	if e != nil || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", errors.New("path outside isolated fixture")
	}
	return p, nil
}
func cpu() float64 {
	var r syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &r) != nil {
		return 0
	}
	return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6
}

type source struct {
	URI      string
	ID       int64
	Repeated bool
	Hash     uint64
}
type phase struct {
	Name                                                                                                 string `json:"name"`
	Operations                                                                                           int    `json:"operations"`
	Seconds, CPUSeconds, AllocatedBytesPerOperation, OperationsPerSecond, P50MS, P95MS, P99MS, MaximumMS float64
}

func measure(ctx context.Context, name string, duration time.Duration, parallel int, sources []source, lookup func(context.Context, string) (int64, bool, error)) (phase, error) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	startCPU := cpu()
	started := time.Now()
	until := started.Add(duration)
	var next atomic.Uint64
	var wait sync.WaitGroup
	latencies := make([][]int64, parallel)
	failures := make([]error, parallel)
	for worker := 0; worker < parallel; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			samples := make([]int64, 0, 4096)
			for time.Now().Before(until) {
				if err := ctx.Err(); err != nil {
					failures[worker] = err
					break
				}
				index := int(next.Add(1)-1) % len(sources)
				expected := sources[index]
				start := time.Now()
				id, repeated, err := lookup(ctx, expected.URI)
				elapsed := time.Since(start).Nanoseconds()
				if err != nil {
					failures[worker] = err
					break
				}
				if id != expected.ID || repeated != expected.Repeated {
					failures[worker] = fmt.Errorf("source lookup diverged at sample %d", index)
					break
				}
				if len(samples) == 100000 {
					failures[worker] = errors.New("latency inventory bound exceeded; comparison inconclusive")
					break
				}
				samples = append(samples, elapsed)
			}
			latencies[worker] = samples
		}(worker)
	}
	wait.Wait()
	seconds := time.Since(started).Seconds()
	usedCPU := cpu() - startCPU
	runtime.ReadMemStats(&after)
	for _, err := range failures {
		if err != nil {
			return phase{}, err
		}
	}
	var samples []int64
	for _, worker := range latencies {
		samples = append(samples, worker...)
	}
	if len(samples) == 0 {
		return phase{}, errors.New("no measured source lookups")
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	q := func(percent int) float64 {
		index := (len(samples)*percent+99)/100 - 1
		return float64(samples[index]) / 1e6
	}
	return phase{Name: name, Operations: len(samples), Seconds: seconds, CPUSeconds: usedCPU, AllocatedBytesPerOperation: float64(after.TotalAlloc-before.TotalAlloc) / float64(len(samples)), OperationsPerSecond: float64(len(samples)) / seconds, P50MS: q(50), P95MS: q(95), P99MS: q(99), MaximumMS: float64(samples[len(samples)-1]) / 1e6}, nil
}
func run() error {
	rootFlag := flag.String("experiment-root", "", "isolated captured fixture")
	sourceFlag := flag.String("source", "", "closed legacy metadata owner")
	nativeFlag := flag.String("native", "", "converted native metadata owner")
	parametersFlag := flag.String("parameters", "", "captured frontier parameters")
	policyFlag := flag.String("policy", "", "isolated captured protection")
	expectedPolicy := flag.String("policy-sha256", "", "current destination policy")
	duration := flag.Duration("duration", 10*time.Second, "per-phase measured duration")
	parallel := flag.Int("parallel", 8, "identical lookup callers in both paths")
	profilesFlag := flag.String("profiles", "", "optional private profile directory")
	prepareRouting := flag.Bool("prepare-host-routing", false, "offline, version-fenced host projection rebuild")
	auditDestinations := flag.String("audit-destinations", "", "audit closed captured detector records against a current destination-policy export; no writes")
	refreshDestinations := flag.String("refresh-detector-destinations", "", "advance protection and clean only the closed detector owners; not URL/queue cleanup")
	reconcileTraps := flag.Bool("reconcile-missing-traps", false, "closed pre-activation clone only: restore absent sanitized trap families from verified source")
	sourceSHA := flag.String("source-sha256", "", "verified capture identity for closed-clone reconciliation")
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
		return errors.New("isolated experiment root required")
	}
	if *parallel < 1 || *parallel > 32 || *duration < time.Second || *duration > time.Minute {
		return errors.New("bounded parallelism and 1s–1m duration required")
	}
	sourcePath, err := isolated(root, *sourceFlag)
	if err != nil {
		return err
	}
	nativePath, err := isolated(root, *nativeFlag)
	if err != nil {
		return err
	}
	parameters, err := isolated(root, *parametersFlag)
	if err != nil {
		return err
	}
	policyPath, err := isolated(root, *policyFlag)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(parameters)
	if err != nil {
		return err
	}
	var params frontier.StoreParams
	if err = json.Unmarshal(raw, &params); err != nil {
		return err
	}
	params.Path = sourcePath
	policy, err := protection.Open(policyPath)
	if err != nil {
		return err
	}
	defer policy.Close()
	recovery := policy.RecoveryPolicy()
	if recovery.Digest != *expectedPolicy {
		return errors.New("captured policy changed")
	}
	matcher := protection.NewMatcher(recovery.Entries, recovery.Targets)
	owner, err := frontier.OpenStore(params)
	if err != nil {
		return err
	}
	defer owner.Close()
	owner.SetProtection(policy)
	owner.EnableEvidenceOwner()
	if *auditDestinations != "" {
		path, e := isolated(root, *auditDestinations)
		if e != nil {
			return e
		}
		raw, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		var current protection.RecoveryPolicy
		if e = json.Unmarshal(raw, &current); e != nil {
			return e
		}
		if e = current.Validate(); e != nil {
			return e
		}
		matcher := protection.NewMatcher(current.Entries, current.Targets)
		cursor, count := "", 0
		started, last := time.Now(), time.Now()
		for {
			page, e := owner.ReplayDetectorRecords(context.Background(), cursor, 128, matcher.Matches, func(frontier.ReplayDetectorRecord) error { return nil })
			if e != nil {
				return e
			}
			count += page.Records
			cursor = page.After
			if time.Since(last) > 5*time.Second {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"phase": "detector-policy-audit", "records": count, "seconds": time.Since(started).Seconds()})
				last = time.Now()
			}
			if page.Complete {
				return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "scope": "closed source detector records only; no URL/queue or backup cleanup claim", "policy": current.Digest, "records": count, "seconds": time.Since(started).Seconds()})
			}
		}
	}
	native, err := lab.Open(nativePath)
	if err != nil {
		return err
	}
	defer native.Close()
	if *reconcileTraps {
		cursor := "trap/family/"
		seen, repaired := 0, 0
		started, last := time.Now(), time.Now()
		done := errors.New("trap family prefix complete")
		for {
			page, err := owner.ReplayDetectorRecords(context.Background(), cursor, 128, matcher.Matches, func(row frontier.ReplayDetectorRecord) error {
				if !strings.HasPrefix(row.Key, "trap/family/") {
					return done
				}
				changed, err := native.RepairMissingTrapFamily(context.Background(), *sourceSHA, row, policy)
				if err != nil {
					return err
				}
				seen++
				if changed {
					repaired++
				}
				return nil
			})
			if err != nil && !errors.Is(err, done) {
				return err
			}
			if time.Since(last) > 5*time.Second {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"phase": "trap-cleanup-reconciliation", "examined": seen, "restored": repaired, "seconds": time.Since(started).Seconds()})
				last = time.Now()
			}
			if errors.Is(err, done) || page.Complete {
				return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "examined": seen, "restored": repaired, "policy": *expectedPolicy, "seconds": time.Since(started).Seconds(), "scope": "absent pre-activation trap families only; no URL, queue or production changes"})
			}
			cursor = page.After
		}
	}
	if *refreshDestinations != "" {
		path, e := isolated(root, *refreshDestinations)
		if e != nil {
			return e
		}
		raw, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		var current protection.RecoveryPolicy
		if e = json.Unmarshal(raw, &current); e != nil {
			return e
		}
		if e = current.Validate(); e != nil {
			return e
		}
		if e = policy.RefreshReplayDestinations(current); e != nil {
			return e
		}
		ctx := context.Background()
		started, last := time.Now(), time.Now()
		scanned := int64(0)
		phase := "source-detector-cleanup"
		ctx = protection.WithCleanupReporter(ctx, func(n int64) {
			scanned += n
			if time.Since(last) > 5*time.Second {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"phase": phase, "records_scanned": scanned, "seconds": time.Since(started).Seconds()})
				last = time.Now()
			}
		})
		matcher := protection.NewMatcher(current.Entries, current.Targets)
		if e = owner.PurgeMatching(ctx, matcher.Matches); e != nil {
			return e
		}
		phase = "native-detector-cleanup"
		if e = native.CleanOfflineDetectorMetadata(ctx, matcher.Matches, false); e != nil {
			return e
		}
		phase = "source-detector-verification"
		if e = owner.VerifyNoMatches(ctx, matcher.Matches); e != nil {
			return e
		}
		phase = "native-detector-verification"
		if e = native.CleanOfflineDetectorMetadata(ctx, matcher.Matches, true); e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "scope": "closed detector owners only; URL/queue runtime activation remains prohibited", "policy": current.Digest, "records_scanned": scanned, "seconds": time.Since(started).Seconds()})
	}
	detector, err := lab.NewDetector(native, owner.EvidenceConfiguration(), policy)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if *prepareRouting {
		started := time.Now()
		last := started
		records := int64(0)
		if err = native.RebuildHostRouting(ctx, owner.EvidenceConfiguration(), policy, func(n int64) {
			records = n
			if time.Since(last) > 5*time.Second {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"phase": "host-routing-build", "records": n, "elapsed_s": time.Since(started).Seconds()})
				last = time.Now()
			}
		}); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "scope": "host-routing projection only; no runtime activation", "records": records, "seconds": time.Since(started).Seconds()})
	}
	cursor := "repeated/source/"
	seen := 0
	selected := map[uint64]source{}
	done := errors.New("sample complete")
	for seen < 50000 {
		page, err := owner.ReplayDetectorRecords(ctx, cursor, 128, matcher.Matches, func(record frontier.ReplayDetectorRecord) error {
			if !strings.HasPrefix(record.Key, "repeated/source/") {
				return done
			}
			seen++
			var p repetition.PageState
			if err := json.Unmarshal(record.Value, &p); err != nil {
				return err
			}
			if p.URI == "" {
				return nil
			}
			sum := sha256.Sum256([]byte(p.URI))
			h := binary.BigEndian.Uint64(sum[:8])
			bucket := h % 512
			if old, ok := selected[bucket]; !ok || h < old.Hash {
				selected[bucket] = source{URI: p.URI, Hash: h}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, done) {
				break
			}
			return err
		}
		cursor = page.After
		if page.Complete {
			break
		}
	}
	if len(selected) < 32 {
		return errors.New("insufficient current captured source records")
	}
	var sources []source
	for _, s := range selected {
		sources = append(sources, s)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Hash < sources[j].Hash })
	digest := sha256.New()
	for i := range sources {
		s := &sources[i]
		id, repeated, err := owner.EvidenceSource(ctx, s.URI)
		if err != nil {
			return err
		}
		s.ID, s.Repeated = id, repeated
		nativeID, nativeRepeated, err := detector.EvidenceSource(ctx, s.URI)
		if err != nil {
			return err
		}
		if nativeID != id || nativeRepeated != repeated {
			return fmt.Errorf("converted source parity failed at sample %d", i)
		}
		digest.Write([]byte(s.URI))
		digest.Write([]byte{0})
	}
	profileDir := ""
	if *profilesFlag != "" {
		profileDir, err = isolated(root, *profilesFlag)
		if err != nil {
			return err
		}
		runtime.SetMutexProfileFraction(5)
		runtime.SetBlockProfileRate(1000000)
	}
	writeProfile := func(name, kind string) error {
		if profileDir == "" {
			return nil
		}
		f, err := os.OpenFile(filepath.Join(profileDir, name+".pprof"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		return pprof.Lookup(kind).WriteTo(f, 0)
	}
	for _, name := range []string{"legacy-before", "native", "legacy-after"} {
		lookup := owner.EvidenceSource
		if name == "native" {
			lookup = detector.EvidenceSource
		}
		var cpuFile *os.File
		if name == "native" && profileDir != "" {
			for _, kind := range []string{"allocs", "mutex", "block"} {
				if err = writeProfile(kind+"-before", kind); err != nil {
					return err
				}
			}
			cpuFile, err = os.OpenFile(filepath.Join(profileDir, "cpu-native.pprof"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			if err = pprof.StartCPUProfile(cpuFile); err != nil {
				cpuFile.Close()
				return err
			}
		}
		result, err := measure(ctx, name, *duration, *parallel, sources, lookup)
		if cpuFile != nil {
			pprof.StopCPUProfile()
			if closeErr := cpuFile.Close(); err == nil {
				err = closeErr
			}
			for _, kind := range []string{"allocs", "mutex", "block"} {
				if e := writeProfile(kind+"-after", kind); err == nil {
					err = e
				}
			}
		}
		if err != nil {
			return err
		}
		if err = json.NewEncoder(os.Stdout).Encode(result); err != nil {
			return err
		}
	}
	positive := 0
	for _, source := range sources {
		if source.Repeated {
			positive++
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "scope": "read-only source-classification screen; not crawler or HTML throughput", "scanned_sources": seen, "repeated_samples": positive, "samples": len(sources), "sample_sha256": hex.EncodeToString(digest.Sum(nil)), "parallel": *parallel, "policy": recovery.Digest})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
