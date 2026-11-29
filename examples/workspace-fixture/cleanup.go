package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/protection"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

var cleanupGates sync.Map

type fixtureCleanupGate struct {
	mu           sync.Mutex
	released     chan struct{}
	active, fail bool
}

func cleanupGate(token string) *fixtureCleanupGate {
	fresh := &fixtureCleanupGate{released: make(chan struct{})}
	v, _ := cleanupGates.LoadOrStore(token, fresh)
	return v.(*fixtureCleanupGate)
}
func (*fixtureCleanupGate) SetProtection(*protection.Policy) {}
func (g *fixtureCleanupGate) PurgeMatching(ctx context.Context, _ func(string) bool) error {
	g.mu.Lock()
	g.active = true
	ch := g.released
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.active = false; g.mu.Unlock() }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
	}
	g.mu.Lock()
	fail := g.fail
	g.mu.Unlock()
	if fail {
		return fmt.Errorf("synthetic cleanup failure")
	}
	return nil
}
func (*fixtureCleanupGate) VerifyNoMatches(ctx context.Context, _ func(string) bool) error {
	return ctx.Err()
}
func init() {
	application.RegisterResource("fixture_cleanup_gate", func(raw json.RawMessage) (interface{}, error) {
		var p struct {
			Token string `json:"token"`
		}
		if e := json.Unmarshal(raw, &p); e != nil {
			return nil, e
		}
		if p.Token == "" {
			return nil, fmt.Errorf("fixture token required")
		}
		return cleanupGate(p.Token), nil
	}, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }}, application.ContentMetadataOnly)
}
func cleanupGateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "POST required", 405)
		return
	}
	var q struct{ Token, Action string }
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&q); e != nil || q.Token == "" {
		http.Error(w, "invalid fixture", 400)
		return
	}
	g := cleanupGate(q.Token)
	g.mu.Lock()
	defer g.mu.Unlock()
	switch q.Action {
	case "fail", "release":
		g.fail = q.Action == "fail"
		select {
		case <-g.released:
		default:
			close(g.released)
		}
	case "clear":
		g.fail = false
	case "status":
	default:
		http.Error(w, "invalid action", 400)
		return
	}
	json.NewEncoder(w).Encode(map[string]bool{"active": g.active, "failed": g.fail})
}

func cleanupBackupFixture(root string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "POST required", 405)
			return
		}
		path := filepath.Join(root, "synthetic-cleanup-backup.jsonl")
		if e := os.WriteFile(path, nil, 0600); e != nil {
			http.Error(w, e.Error(), 500)
			return
		}
		digest := sha256.Sum256(nil)
		json.NewEncoder(w).Encode(map[string]string{"path": path, "sha256": fmt.Sprintf("%x", digest), "host": "fixture-host", "format": "jsonl"})
	}
}
