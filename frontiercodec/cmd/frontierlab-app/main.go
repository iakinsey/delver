// frontierlab-app runs the ordinary application with the experimental native
// frontier constructor. It is deliberately absent from the production build.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
)

func beneath(root, path string) bool {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, resolved)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func register(root string, nativeDetector, memoryOnly, concurrentEvidence, groupEvidence, memoizeURLReads, versionEvidenceReads, finishKnownDiscoveries, repeatedFrames bool) {
	application.RegisterResourceWithRuntime("frontier_store", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		p := frontier.StoreParams{Retention: frontier.DefaultRetention()}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&p); err != nil {
			return nil, err
		}
		if !beneath(root, p.Path) || !beneath(root, p.Path+".shards") {
			return nil, errors.New("prebuilt isolated evidence and shard directories required")
		}
		if deps.Configuration.RetainTextContent {
			return nil, errors.New("experimental text and n-gram retention must remain disabled")
		}
		client := deps.Configuration.HTTPClient
		if client.Protection == nil || !client.RequireProxy || client.Socks5Url == "" || len(client.AllowedHostSuffixes) != 1 || client.AllowedHostSuffixes[0] != "onion" {
			return nil, errors.New("captured protection, required SOCKS proxy and onion restriction required")
		}
		if deps.Configuration.Traps != nil {
			p.Traps = deps.Configuration.Traps
		}
		p.ExcludedExtensions = append(p.ExcludedExtensions, client.ExcludedExtensions...)
		rawManifest, err := os.ReadFile(filepath.Join(p.Path+".shards", "manifest.json"))
		if err != nil {
			return nil, err
		}
		var manifest lab.Manifest
		if err = json.Unmarshal(rawManifest, &manifest); err != nil {
			return nil, err
		}
		if err = manifest.Validate(); err != nil {
			return nil, err
		}
		budget := p.CacheBudgetMB
		if budget == 0 {
			budget = 64
		}
		// The temporary legacy evidence owner shares, rather than adds to, the
		// captured total cache allocation. This bridge is not a sharded family model.
		workbenchBudget := int64(0)
		if concurrentEvidence {
			workbenchBudget = 2 << 20
		}
		if manifest.BudgetBytes+(32<<20) > int64(budget)<<20 {
			return nil, errors.New("shards plus evidence exceed captured frontier cache budget")
		}
		p.CacheBudgetMB = 32
		var native *lab.Lab
		if memoryOnly {
			native, err = lab.OpenMemoryOnlyDiagnostic(ctx, p.Path+".shards", 64<<20)
		} else {
			native, err = lab.OpenWithCacheReserve(p.Path+".shards", workbenchBudget)
		}
		if err != nil {
			return nil, err
		}
		if concurrentEvidence {
			if err = native.RecoverNativeEvidence(ctx, client.Protection); err != nil {
				native.Close()
				return nil, err
			}
			if err = native.EnableConcurrentEvidence(); err != nil {
				native.Close()
				return nil, err
			}
		}
		if repeatedFrames {
			if err = native.EnableRepeatedFrames(); err != nil {
				native.Close()
				return nil, err
			}
		}
		if groupEvidence {
			if err = native.EnableEvidenceGrouping(); err != nil {
				native.Close()
				return nil, err
			}
		}
		if finishKnownDiscoveries {
			if err = native.EnableKnownDiscoveryCompletion(); err != nil {
				native.Close()
				return nil, err
			}
		}
		if versionEvidenceReads {
			if err = native.EnableEvidenceReadVersions(); err != nil {
				native.Close()
				return nil, err
			}
		}
		if memoizeURLReads {
			if err = native.EnableURLReadMemoization(); err != nil {
				native.Close()
				return nil, err
			}
		}
		evidence, err := frontier.OpenStore(p)
		if err != nil {
			native.Close()
			return nil, err
		}
		evidence.SetProtection(client.Protection)
		constructor := lab.NewWorkerStore
		if nativeDetector {
			constructor = lab.NewNativeDetectorWorkerStore
		}
		store, err := constructor(ctx, native, p, client.Protection, evidence)
		if err != nil {
			evidence.Close()
			native.Close()
			return nil, err
		}
		return store, nil
	}, application.ContentMetadataOnly)
}

func run() error {
	rootFlag := flag.String("experiment-root", "", "existing isolated application root")
	residentBaseline := flag.String("resident-baseline", "", "protected captured resident baseline manifest; synthetic private-network mode only")
	address := flag.String("listen", "127.0.0.1:18081", "isolated workspace listener")
	profilePath := flag.String("cpu-profile", "", "optional isolated diagnostic CPU profile")
	waitProfiles := flag.String("wait-profiles", "", "optional isolated directory for blocking and mutex diagnostics")
	windowCPU := flag.Bool("cpu-window", false, "SIGUSR1 starts/stops the isolated CPU profile, excluding startup")
	repeatedFrames := flag.Bool("compact-repeated-frames", false, "experimental typed repeated-family storage")
	nativeDetector := flag.Bool("native-detector", false, "experimental sharded detector ownership; isolated fixture only")
	memoryOnly := flag.Bool("memory-only-native-diagnostic", false, "NON-DURABLE native-write CPU ceiling; synthetic private-network fixture only")
	concurrentEvidence := flag.Bool("concurrent-native-evidence", false, "experimental independent URL and evidence ownership inside native shards")
	groupEvidence := flag.Bool("group-native-evidence", false, "experimental synchronous coalescing of already-waiting evidence")
	finishKnownDiscoveries := flag.Bool("finish-known-discoveries", false, "experimental completion of unchanged known discoveries before staging")
	versionEvidenceReads := flag.Bool("version-native-evidence-reads", false, "experimental optimistic logical-generation validation")
	memoizeURLReads := flag.Bool("memoize-native-url-reads", false, "experimental transaction-scoped memoization of owned URL reads")
	flag.Parse()
	root, err := filepath.EvalSymlinks(*rootFlag)
	if err != nil {
		return err
	}
	base := "/var/lib/delver-experiments"
	if root == base || !beneath(base, root) {
		return errors.New("application root must be below /var/lib/delver-experiments")
	}
	host, port, err := net.SplitHostPort(*address)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || host != "127.0.0.1" || number < 18000 || number > 18999 {
		return errors.New("isolated loopback listener in the 18000–18999 range required")
	}
	// Experiments must also hide production storage through their service mount
	// namespace. Merely using another configured output directory is insufficient.
	if info, err := os.Stat("/var/lib/delver"); err == nil && info.Mode().Perm() != 0 {
		return errors.New("production storage must be inaccessible in the experiment mount namespace")
	}
	if *residentBaseline != "" {
		interfaces, err := net.Interfaces()
		if err != nil || os.Getenv("DELVER_WORKSPACE_FIXTURE_MODE") != "frontier-ceiling" || len(interfaces) != 1 || interfaces[0].Name != "lo" {
			return errors.New("resident prototype requires controlled synthetic fixture and private loopback-only network")
		}
		if *nativeDetector || *memoryOnly || *concurrentEvidence || *groupEvidence || *memoizeURLReads || *versionEvidenceReads || *finishKnownDiscoveries || *repeatedFrames {
			return errors.New("resident model cannot be combined with legacy native experiment flags")
		}
	}
	if *memoryOnly {
		interfaces, err := net.Interfaces()
		if err != nil || !*nativeDetector || os.Getenv("DELVER_WORKSPACE_FIXTURE_MODE") != "frontier-ceiling" || len(interfaces) != 1 || interfaces[0].Name != "lo" {
			return errors.New("memory-only diagnostic requires the synthetic fixture and a private loopback-only network")
		}
	}
	if *profilePath != "" {
		if !beneath(root, filepath.Dir(*profilePath)) {
			return errors.New("profile parent must be inside the isolated root")
		}
		profile, err := os.OpenFile(*profilePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		if *windowCPU {
			defer profile.Close()
			defer windowCPUProfile(profile)()
		} else {
			if err = pprof.StartCPUProfile(profile); err != nil {
				profile.Close()
				return err
			}
			defer profile.Close()
			defer pprof.StopCPUProfile()
		}
	}
	if *waitProfiles != "" {
		if !beneath(root, *waitProfiles) {
			return errors.New("wait profile directory must be inside the isolated root")
		}
		// Sample waits rather than tracing every blocking operation. These
		// diagnostics are exclusive to this isolated executable.
		runtime.SetBlockProfileRate(1_000_000)
		previous := runtime.SetMutexProfileFraction(5)
		defer runtime.SetBlockProfileRate(0)
		defer runtime.SetMutexProfileFraction(previous)
		for _, name := range []string{"block", "mutex", "goroutine"} {
			file, err := os.OpenFile(filepath.Join(*waitProfiles, name+".pprof"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			defer file.Close()
			defer func(name string, file *os.File) {
				if err := pprof.Lookup(name).WriteTo(file, 0); err != nil {
					fmt.Fprintln(os.Stderr, "write diagnostic profile:", err)
				}
			}(name, file)
		}
		// A diagnostic controller can capture live shutdown waits without
		// interrupting workers or adding a remotely accessible debug endpoint.
		dumps := make(chan os.Signal, 1)
		done := make(chan struct{})
		var joined sync.WaitGroup
		signal.Notify(dumps, syscall.SIGUSR2)
		joined.Add(1)
		go func() {
			defer joined.Done()
			for {
				select {
				case <-done:
					return
				case <-dumps:
					stamp := time.Now().UnixNano()
					// Start/end dumps let pprof subtract startup and shutdown waits
					// from the steady measurement window. No runtime API is added.
					for _, name := range []string{"goroutine", "mutex", "block"} {
						path := filepath.Join(*waitProfiles, fmt.Sprintf("%s-live-%d.pprof", name, stamp))
						file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
						if err != nil {
							fmt.Fprintln(os.Stderr, "open live diagnostic profile:", err)
							continue
						}
						if err = pprof.Lookup(name).WriteTo(file, 0); err != nil {
							fmt.Fprintln(os.Stderr, "write live diagnostic profile:", err)
						}
						file.Close()
					}
				}
			}
		}()
		defer func() { signal.Stop(dumps); close(done); joined.Wait() }()
	}
	if *concurrentEvidence && (!*nativeDetector || *memoryOnly) {
		return errors.New("concurrent native evidence requires durable native detector ownership")
	}
	if (*groupEvidence || *memoizeURLReads || *versionEvidenceReads || *finishKnownDiscoveries || *repeatedFrames) && !*concurrentEvidence {
		return errors.New("grouped native evidence requires concurrent native evidence")
	}
	if *residentBaseline != "" {
		registerResident(root, *residentBaseline)
	} else {
		register(root, *nativeDetector, *memoryOnly, *concurrentEvidence, *groupEvidence, *memoizeURLReads, *versionEvidenceReads, *finishKnownDiscoveries, *repeatedFrames)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return application.ServeWorkspace(ctx, application.Options{DataDirectory: filepath.Join(root, "workspace"), Address: *address, StartupTimeout: 10 * time.Minute})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
