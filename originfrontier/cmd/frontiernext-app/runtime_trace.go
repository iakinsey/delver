package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/trace"
	"strings"
	"syscall"
)

// This is available only in the isolated diagnostic executable. The caller
// validates the sandbox before installing this optional signal handler.
func configureRuntimeTrace(ctx context.Context, root, path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil || !strings.HasPrefix(parent, root+string(filepath.Separator)) {
		return nil, errors.New("runtime trace must stay inside isolated root")
	}
	ctx, cancel := context.WithCancel(ctx)
	toggle := make(chan os.Signal, 1)
	signal.Notify(toggle, syscall.SIGUSR2)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		var file *os.File
		finish := func() {
			if file != nil {
				trace.Stop()
				if err := file.Close(); err != nil {
					fmt.Fprintln(os.Stderr, "runtime trace close:", err)
				}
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
				f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err == nil {
					err = trace.Start(f)
				}
				if err != nil {
					if f != nil {
						f.Close()
					}
					fmt.Fprintln(os.Stderr, "runtime trace:", err)
					continue
				}
				file = f
			}
		}
	}()
	return func() { signal.Stop(toggle); cancel(); <-finished }, nil
}
