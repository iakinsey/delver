package application

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetiredFrontierDeployedBinaryFormatFence(t *testing.T) {
	binary := os.Getenv("DELVER_ORIGIN_BASELINE_BINARY")
	if binary == "" {
		t.Skip("set DELVER_ORIGIN_BASELINE_BINARY to verify the retired-artifact fence")
	}
	absolute, err := filepath.Abs(binary)
	require.NoError(t, err)
	root := t.TempDir()
	w, err := NewWorkspace(context.Background(), Options{DataDirectory: filepath.Join(root, "run-data/workspace"), MaintenanceOnly: true})
	require.NoError(t, err)
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"https://fixture.test/"}
	w.mu.Lock()
	w.records["crawl"] = &CrawlRecord{ID: "crawl", Revision: 1, Definition: d, Runs: []CrawlRun{{ID: "run", State: "stopped", Desired: "stopped", Definition: d, FrontierArchives: []string{"frontier-archive-" + strings.Repeat("a", 64)}}}}
	err = w.saveLocked()
	w.mu.Unlock()
	require.NoError(t, err)
	require.NoError(t, w.Close())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	old := exec.CommandContext(ctx, absolute, "-listen", "127.0.0.1:0")
	old.Dir = root
	output, err := old.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "unsupported workspace schema 7")
	require.NoError(t, ctx.Err())
}

// Uses the preserved deployed executable, rather than a reconstruction of its
// source, to verify the workspace fence and restoration of registry compatibility.
// The workspace is synthetic and empty, so neither executable can crawl.
func TestWorkspaceOriginDeployedBinaryFormatFence(t *testing.T) {
	binary := os.Getenv("DELVER_ORIGIN_BASELINE_BINARY")
	if binary == "" {
		t.Skip("set DELVER_ORIGIN_BASELINE_BINARY to the preserved deployed executable")
	}
	absolute, err := filepath.Abs(binary)
	require.NoError(t, err)
	root := t.TempDir()
	options := Options{DataDirectory: filepath.Join(root, "run-data/workspace")}
	w, err := NewWorkspace(context.Background(), options)
	require.NoError(t, err)
	w.mu.Lock()
	err = w.saveLocked()
	w.mu.Unlock()
	require.NoError(t, err)
	require.NoError(t, w.fenceOriginCatalogFormat())
	require.NoError(t, w.Close())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	old := exec.CommandContext(ctx, absolute, "-listen", "127.0.0.1:0")
	old.Dir = root
	output, err := old.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "unsupported workspace schema 4")
	require.NoError(t, ctx.Err(), "old executable failed to reject the format promptly")
	w, err = NewWorkspace(context.Background(), options)
	require.NoError(t, err)
	require.NoError(t, w.restoreOriginRegistryIfCompatible(context.Background()))
	require.NoError(t, w.Close())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	old = exec.CommandContext(ctx, absolute, "-listen", address)
	old.Dir = root
	require.NoError(t, old.Start())
	defer func() {
		_ = old.Process.Signal(os.Interrupt)
		_ = old.Wait()
	}()
	client := &http.Client{Timeout: 250 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	var response struct {
		Success bool `json:"success"`
	}
	for attempt := 0; attempt < 100; attempt++ {
		result, err := client.Post("http://"+address+"/workspace/settings", "application/json", bytes.NewBufferString("{}"))
		if err == nil {
			err = json.NewDecoder(result.Body).Decode(&response)
			_ = result.Body.Close()
			if err == nil && response.Success {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	require.True(t, response.Success, "deployed binary could not reopen the restored empty workspace")
}
