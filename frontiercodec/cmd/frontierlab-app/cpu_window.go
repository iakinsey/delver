package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime/pprof"
	"sync"
	"syscall"
)

// Only the isolated experimental executable exposes this local signal. Worker
// contracts, runtime APIs and production profiling remain unchanged.
func windowCPUProfile(file *os.File) func() {
	toggles := make(chan os.Signal, 1)
	done := make(chan struct{})
	var joined sync.WaitGroup
	signal.Notify(toggles, syscall.SIGUSR1)
	joined.Add(1)
	go func() {
		defer joined.Done()
		active, finished := false, false
		defer func() {
			if active {
				pprof.StopCPUProfile()
			}
		}()
		for {
			select {
			case <-done:
				return
			case <-toggles:
				if active {
					pprof.StopCPUProfile()
					active, finished = false, true
					fmt.Fprintln(os.Stderr, "isolated CPU window finished")
				} else if !finished {
					if err := pprof.StartCPUProfile(file); err != nil {
						fmt.Fprintln(os.Stderr, "isolated CPU window failed:", err)
						finished = true
					} else {
						active = true
						fmt.Fprintln(os.Stderr, "isolated CPU window started")
					}
				}
			}
		}
	}()
	return func() { signal.Stop(toggles); close(done); joined.Wait() }
}
