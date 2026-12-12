package crawler

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/protection"
)

func TestNativeWorkersRetainCapacityAfterLateQuarantines(t *testing.T) {
	RegisterNative()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	var blocked, allowed atomic.Int64
	failures := make(chan error, 16)
	// This proxy serves synthetic responses itself; no destination is contacted.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Hostname(), "quarantined-") {
			_, err := policy.Trigger(r.URL.String(), "synthetic-capacity-fault", "crawl", "run", 0)
			if !errors.Is(err, protection.ErrBlocked) {
				failures <- fmt.Errorf("controlled quarantine: %w", err)
			}
			blocked.Add(1)
		} else {
			allowed.Add(1)
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><title>Harmless capacity fixture</title><p>Controlled response.</p></html>")
	}))
	defer proxy.Close()
	definition := application.DefaultCrawlDefinition()
	definition.Scope = "open_web"
	definition.RequestDelay = "0s"
	definition.Fetch.Mode = "fixed"
	definition.Fetch.Concurrency = 4
	definition.Fetch.Maximum = 4
	definition.Proxy = application.ProxySettings{Mode: "http", URL: proxy.URL}
	definition.Network.RequireProxy = true
	definition.Network.RestrictHosts = true
	definition.Network.AllowedHostSuffixes = []string{"test"}
	robots := false
	definition.Network.RespectRobots = &robots
	definition.Termination.WhenDrained = true
	definition.RepeatedPages.Mode = "off"
	for i := 0; i < 8; i++ {
		definition.Seeds = append(definition.Seeds, fmt.Sprintf("http://quarantined-%d.test/", i))
	}
	for i := 0; i < 12; i++ {
		definition.Seeds = append(definition.Seeds, fmt.Sprintf("http://allowed-%d.test/", i))
	}
	app, err := application.CompileOriginCrawl(root, "run", definition)
	if err != nil {
		t.Fatal(err)
	}
	app.Config.HTTPClient.Protection = policy
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- application.Run(ctx, app) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("workers failed to stop")
		}
	}()
	countResults := func() (int, error) {
		file, err := os.Open(filepath.Join(root, "results.jsonl"))
		if os.IsNotExist(err) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		defer file.Close()
		rows := 0
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			raw := scanner.Bytes()
			var envelope struct {
				Message json.RawMessage `json:"message"`
			}
			if err = json.Unmarshal(raw, &envelope); err != nil {
				return rows, err
			}
			if len(envelope.Message) > 0 {
				raw = envelope.Message
			}
			var record struct {
				URI      string                     `json:"uri"`
				Features map[string]json.RawMessage `json:"features"`
			}
			if err = json.Unmarshal(raw, &record); err != nil {
				return rows, err
			}
			if !strings.HasPrefix(record.URI, "http://allowed-") {
				return rows, fmt.Errorf("quarantined result was committed")
			}
			if _, ok := record.Features["text"]; ok {
				return rows, fmt.Errorf("plaintext retained")
			}
			if _, ok := record.Features["ngram"]; ok {
				return rows, fmt.Errorf("ngrams retained")
			}
			rows++
		}
		return rows, scanner.Err()
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-failures:
			t.Fatal(err)
		default:
		}
		rows, err := countResults()
		if err != nil {
			t.Fatal(err)
		}
		if rows == 12 && blocked.Load() == 8 && allowed.Load() == 12 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	rows, _ := countResults()
	t.Fatalf("quarantines consumed unrelated fetch capacity: blocked=%d allowed=%d results=%d", blocked.Load(), allowed.Load(), rows)
}
