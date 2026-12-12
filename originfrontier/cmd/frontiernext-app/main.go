// frontiernext-app is an isolated RAM-backed diagnostic, never a production
// entry point. Its workers use the existing public worker and queue model.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/originfrontier/crawler"
)

func run() error {
	root := flag.String("experiment-root", "", "isolated existing experiment directory")
	address := flag.String("listen", "127.0.0.1:18081", "isolated loopback listener")
	owners := flag.String("owners", "", "protected active metadata capture")
	records := flag.String("records", "", "protected record metadata capture")
	ownersSHA := flag.String("owners-sha256", "", "verified capture hash")
	recordsSHA := flag.String("records-sha256", "", "verified capture hash")
	shards := flag.Int("shards", 4, "independent scheduling owners")
	projection := flag.String("projection", "", "optional prebuilt protected RAM fixture")
	projectionSHA := flag.String("projection-sha256", "", "verified RAM fixture hash")
	live := flag.Bool("isolated-live-proxy", false, "explicit isolated proxy-only live experiment")
	profile := flag.String("cpu-profile", "", "isolated CPU profile toggled by SIGUSR1")
	runtimeTrace := flag.String("runtime-trace", "", "isolated runtime trace toggled by SIGUSR2")
	flag.Parse()
	resolved, err := filepath.EvalSymlinks(*root)
	if err != nil {
		return err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resolved, "/var/lib/delver-experiments/") {
		return errors.New("isolated experiment root required")
	}
	host, port, err := net.SplitHostPort(*address)
	if err != nil {
		return err
	}
	p, err := strconv.Atoi(port)
	if err != nil || host != "127.0.0.1" || p < 18000 || p > 18999 {
		return errors.New("isolated loopback listener required")
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	if *live {
		if os.Geteuid() == 0 || os.Getenv("DELVER_EXPERIMENT_LIVE_PROXY") != "socks5h://127.0.0.1:5567" {
			return errors.New("explicit non-root isolated live proxy environment required")
		}
	} else if len(interfaces) != 1 || interfaces[0].Name != "lo" || os.Getenv("DELVER_WORKSPACE_FIXTURE_MODE") != "frontier-ceiling" {
		return errors.New("synthetic diagnostic requires private loopback-only network")
	}

	if info, err := os.Stat("/var/lib/delver"); err == nil && info.Mode().Perm() != 0 {
		return errors.New("production storage must be masked")
	}
	if len(*ownersSHA) != 64 || len(*recordsSHA) != 64 {
		return errors.New("capture hashes required")
	}
	if *live {
		if err := checkLiveRegistry(resolved); err != nil {
			return err
		}
	}
	if err := checkExperimentRegistry(resolved); err != nil {
		return err
	}
	crawler.RegisterRAMDiagnostic(capture.Spec{ProjectionPath: *projection, ProjectionSHA256: *projectionSHA, Owners: *owners, Records: *records, OwnersSHA256: *ownersSHA, RecordsSHA256: *recordsSHA, Shards: *shards, RememberHistory: true})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	finishTrace, err := configureRuntimeTrace(ctx, resolved, *runtimeTrace)
	if err != nil {
		return err
	}
	defer finishTrace()
	if *profile != "" {
		parent, err := filepath.EvalSymlinks(filepath.Dir(*profile))
		if err != nil || !strings.HasPrefix(parent, resolved+string(filepath.Separator)) {
			return errors.New("profile must stay inside isolated root")
		}
		toggle := make(chan os.Signal, 1)
		signal.Notify(toggle, syscall.SIGUSR1)
		defer signal.Stop(toggle)
		finished := make(chan struct{})
		defer func() { stop(); <-finished }()
		go func() {
			defer close(finished)
			var file *os.File
			finish := func() {
				if file != nil {
					pprof.StopCPUProfile()
					_ = file.Close()
					file = nil
				}
			}
			defer finish()
			for {
				select {
				case <-ctx.Done():
					return
				case <-toggle:
					if file != nil {
						finish()
						continue
					}
					f, err := os.OpenFile(*profile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
					if err == nil {
						err = pprof.StartCPUProfile(f)
					}
					if err != nil {
						if f != nil {
							_ = f.Close()
						}
						fmt.Fprintln(os.Stderr, "CPU profile:", err)
						continue
					}
					file = f
				}
			}
		}()
	}
	return application.ServeWorkspace(ctx, application.Options{DataDirectory: filepath.Join(resolved, "workspace"), Address: *address, StartupTimeout: 10 * time.Minute})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Fail before resource construction if a copied fixture points to another
// experiment. Production masking alone cannot detect cross-experiment reads.
func checkExperimentRegistry(root string) error {
	f, err := os.Open(filepath.Join(root, "workspace", "crawls.json"))
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.UseNumber()
	var registry interface{}
	if err = dec.Decode(&registry); err != nil {
		return err
	}
	var walk func(interface{}) error
	walk = func(value interface{}) error {
		switch v := value.(type) {
		case string:
			if strings.HasPrefix(v, "/var/lib/delver/") || strings.HasPrefix(v, "/etc/delver/") || strings.HasPrefix(v, "/opt/delver/") {
				return errors.New("production path in experiment registry")
			}
			if strings.HasPrefix(v, "/var/lib/delver-experiments/") && !strings.HasPrefix(filepath.Clean(v), root+string(filepath.Separator)) {
				return errors.New("cross-experiment path in registry")
			}
		case map[string]interface{}:
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		case []interface{}:
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(registry)
}
