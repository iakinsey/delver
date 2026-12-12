package crawler

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestOriginGuidedPipelineFourStrategiesAndRetention(t *testing.T) {
	RegisterNative()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/" {
			fmt.Fprint(w, `<html><title>Fixture</title><a href="/one">One</a><a href="/two">Two</a></html>`)
		} else {
			fmt.Fprint(w, `<html><title>Child</title><p>Harmless fixture content.</p></html>`)
		}
	}))
	defer server.Close()
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			root := t.TempDir()
			p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			d := application.DefaultCrawlDefinition()
			d.Seeds = []string{server.URL + "/"}
			d.Strategy = strategy
			d.RequestDelay = "0s"
			d.Scope = "same_origin"
			d.Termination.WhenDrained = true
			d.Retention = frontier.Retention{CleanupInterval: frontier.Lifetime(time.Minute), CleanupBatchSize: 128}
			respectRobots := false
			d.Network.RespectRobots = &respectRobots
			d.Fetch.Mode = "fixed"
			d.Fetch.Concurrency = 4
			app, err := application.CompileOriginCrawl(root, "run", d)
			if err != nil {
				t.Fatal(err)
			}
			app.Config.HTTPClient.Protection = p

			// The old request queue and staged database overlap deliberately.
			// Both must drain through unchanged worker messages without fetching
			// the same legacy discovery twice.
			legacyRequest := message.FetcherRequest{URI: server.URL + "/legacy", ScopeRoot: server.URL + "/", Depth: 1}
			old, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(root, "frontier")})
			if err != nil {
				t.Fatal(err)
			}
			if err = old.StageDiscovery(context.Background(), "legacy-analysis", []message.FetcherRequest{legacyRequest}); err != nil {
				t.Fatal(err)
			}
			if err = old.Close(); err != nil {
				t.Fatal(err)
			}
			oldQueue, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(root, "requests"), CrawlID: "run", MaxAttempts: 3, AcceptFrontierGenerations: true})
			if err != nil {
				t.Fatal(err)
			}
			oldMessage, err := types.NewMessage(legacyRequest, types.FetcherRequestType)
			if err != nil {
				t.Fatal(err)
			}
			if err = oldQueue.Put(oldMessage, 0); err != nil {
				t.Fatal(err)
			}
			if err = oldQueue.(interface{ Close() error }).Close(); err != nil {
				t.Fatal(err)
			}
			for _, r := range app.Resources {
				if r.Name == "requests" && r.Type != "origin_frontier" {
					t.Fatal("wrong scheduling backend", r)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- application.Run(ctx, app) }()
			count := func() int {
				f, e := os.Open(filepath.Join(root, "results.jsonl"))
				if os.IsNotExist(e) {
					return 0
				}
				if e != nil {
					t.Fatal(e)
				}
				defer f.Close()
				n := 0
				s := bufio.NewScanner(f)
				for s.Scan() {
					var v map[string]interface{}
					if json.Unmarshal(s.Bytes(), &v) != nil {
						continue
					}
					fields := v
					if nested, ok := v["message"].(map[string]interface{}); ok {
						fields = nested
					}
					if features, ok := fields["features"].(map[string]interface{}); ok {
						if _, exists := features["text"]; exists {
							t.Fatal("retention disabled but plaintext was saved")
						}
						if _, exists := features["ngram"]; exists {
							t.Fatal("retention disabled but ngrams were saved")
						}
					}
					n++
				}
				return n
			}
			deadline := time.Now().Add(15 * time.Second)
			for count() < 4 && time.Now().Before(deadline) {
				select {
				case err := <-done:
					t.Fatal("runtime exited before completing fixture", err)
				case <-time.After(20 * time.Millisecond):
				}
			}
			n := count()
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("runtime failed to stop")
			}
			if n != 4 {
				t.Fatalf("expected 4 saved pages, got %d", n)
			}
		})
	}
}

func TestOriginGuidedPipelineFiniteRetentionAndPeriodicRevisits(t *testing.T) {
	RegisterNative()
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, `<html><title>Fixture</title><p>Harmless periodic fixture.</p></html>`)
			}))
			defer server.Close()
			root := t.TempDir()
			policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer policy.Close()
			d := application.DefaultCrawlDefinition()
			d.Strategy = strategy
			d.Seeds = []string{server.URL + "/"}
			d.Scope = "same_origin"
			d.RequestDelay = "0s"
			d.Revisit = "30ms"
			d.Termination.WhenDrained = false
			d.Traps.Enabled = false
			d.RepeatedPages.Mode = "off"
			d.Fetch.Mode = "fixed"
			d.Fetch.Concurrency = 2
			no := false
			d.Network.RespectRobots = &no
			d.Retention = frontier.Retention{CompletedFor: frontier.Lifetime(10 * time.Millisecond), FailedFor: frontier.Lifetime(10 * time.Millisecond), DedupFor: frontier.Lifetime(20 * time.Millisecond), CleanupInterval: frontier.Lifetime(time.Millisecond), CleanupBatchSize: 128}
			app, err := application.CompileOriginCrawl(root, "same-run", d)
			if err != nil {
				t.Fatal(err)
			}
			app.Config.HTTPClient.Protection = policy
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- application.Run(ctx, app) }()
			// A due revisit remains an obligation even when both terminal detail and
			// dedup retention expire first. No new seeds or external traffic are used.
			deadline := time.Now().Add(8 * time.Second)
			for requests.Load() < 5 && time.Now().Before(deadline) {
				select {
				case e := <-done:
					t.Fatal("periodic runtime exited", e)
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel()
			select {
			case e := <-done:
				if e != nil {
					t.Fatal(e)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("periodic runtime failed to stop")
			}
			if requests.Load() < 5 {
				t.Fatal("periodic frontier did not revisit after expiry", requests.Load())
			}
			stopped := requests.Load()
			time.Sleep(50 * time.Millisecond)
			if requests.Load() != stopped {
				t.Fatal("requests continued after shutdown")
			}
			file, e := os.Open(filepath.Join(root, "results.jsonl"))
			if e != nil {
				t.Fatal(e)
			}
			defer file.Close()
			scan := bufio.NewScanner(file)
			saved := 0
			for scan.Scan() {
				var record message.CompositeAnalysis
				if e = json.Unmarshal(scan.Bytes(), &record); e != nil {
					t.Fatal(e)
				}
				if record.URI == "" {
					var envelope types.Message
					if e = json.Unmarshal(scan.Bytes(), &envelope); e != nil {
						t.Fatal(e)
					}
					if e = json.Unmarshal(envelope.Message, &record); e != nil {
						t.Fatal(e)
					}
				}
				if _, ok := record.Features["text"]; ok {
					t.Fatal("retention disabled but text saved")
				}
				if _, ok := record.Features["ngram"]; ok {
					t.Fatal("retention disabled but ngrams saved")
				}
				saved++
			}
			if e = scan.Err(); e != nil {
				t.Fatal(e)
			}
			if saved < 4 {
				t.Fatal("revisits did not reach saved records", saved)
			}
		})
	}
}

func TestOriginGuidedPipelineHonorsRequestBudget(t *testing.T) {
	RegisterNative()
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><a href="/one">One</a><a href="/two">Two</a></html>`)
	}))
	defer server.Close()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	d := application.DefaultCrawlDefinition()
	d.Seeds = []string{server.URL + "/"}
	d.Scope = "same_origin"
	d.Termination.WhenDrained = true
	d.Termination.MaxRequests = 1
	d.RequestDelay = "0s"
	d.Traps.Enabled = false
	d.RepeatedPages.Mode = "off"
	d.Fetch.Mode = "fixed"
	d.Fetch.Concurrency = 2
	no := false
	d.Network.RespectRobots = &no
	app, err := application.CompileOriginCrawl(root, "same-run", d)
	if err != nil {
		t.Fatal(err)
	}
	app.Config.HTTPClient.Protection = policy
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- application.Run(ctx, app) }()
	deadline := time.Now().Add(3 * time.Second)
	for attempts.Load() < 2 && time.Now().Before(deadline) {
		select {
		case e := <-done:
			t.Fatal("runtime exited", e)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runtime failed to stop")
	}
	if attempts.Load() != 1 {
		t.Fatal("request budget violated", attempts.Load())
	}
}
