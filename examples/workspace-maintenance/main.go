// workspace-maintenance opens the existing workspace API without starting
// crawl runtimes or background cleanup. It is used for owner-controlled
// migration of a workspace whose saved desired state is running.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/originfrontier/crawler"
)

func main() {
	options := application.Options{MaintenanceOnly: true}
	flag.StringVar(&options.DataDirectory, "workspace", "", "Existing workspace directory")
	flag.StringVar(&options.Address, "listen", "127.0.0.1:8081", "Maintenance API listen address")
	flag.Parse()
	if options.DataDirectory == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: workspace-maintenance -workspace DIRECTORY [-listen ADDRESS]")
		os.Exit(2)
	}
	if _, err := os.Stat(filepath.Join(options.DataDirectory, "crawls.json")); err != nil {
		fmt.Fprintln(os.Stderr, "existing workspace registry:", err)
		os.Exit(1)
	}
	crawler.RegisterNative()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := application.ServeWorkspace(ctx, options); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
