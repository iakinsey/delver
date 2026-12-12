//go:build delverprofile

package main

// This optional diagnostic build uses the ordinary application entry point.
// It exposes no listener and is excluded from production builds. Profiles may
// only be written into an explicitly supplied private experiment directory.
import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
)

func init() {
	root := os.Getenv("DELVER_DIAGNOSTIC_PROFILES")
	if root == "" {
		return
	}
	abs, err := filepath.Abs(root)
	resolved, resolveErr := filepath.EvalSymlinks(root)
	info, statErr := os.Stat(root)
	if err != nil || resolveErr != nil || statErr != nil || resolved != abs || !strings.HasPrefix(abs, "/var/lib/delver-experiments/") || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		fmt.Fprintln(os.Stderr, "diagnostic profiles require an existing private experiment directory")
		os.Exit(2)
	}
	signals := make(chan os.Signal, 4)
	runtime.SetBlockProfileRate(1_000_000)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2)
	go func() {
		var cpu *os.File
		sequence := 0
		for sig := range signals {
			if sig == syscall.SIGUSR1 && cpu != nil {
				pprof.StopCPUProfile()
				cpu.Close()
				cpu = nil
				continue
			}
			sequence++
			name := "cpu"
			if sig == syscall.SIGUSR2 {
				name = "goroutine"
			}
			f, err := os.OpenFile(filepath.Join(abs, fmt.Sprintf("%s-%03d.pprof", name, sequence)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				fmt.Fprintln(os.Stderr, "diagnostic profile:", err)
				continue
			}
			if sig == syscall.SIGUSR2 {
				err = pprof.Lookup("goroutine").WriteTo(f, 0)
				f.Close()
				block, openErr := os.OpenFile(filepath.Join(abs, fmt.Sprintf("block-%03d.pprof", sequence)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if openErr == nil {
					openErr = pprof.Lookup("block").WriteTo(block, 0)
					block.Close()
				}
				if openErr != nil {
					fmt.Fprintln(os.Stderr, "diagnostic block profile:", openErr)
				}
			} else {
				err = pprof.StartCPUProfile(f)
				if err == nil {
					cpu = f
				} else {
					f.Close()
				}
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "diagnostic profile:", err)
			}
		}
	}()
}
