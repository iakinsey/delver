package application

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

type archivePurgeFixture struct {
	purges, verifications, closes int
	policy                        *protection.Policy
	fail                          error
}

func (a *archivePurgeFixture) SetProtection(p *protection.Policy) { a.policy = p }
func (a *archivePurgeFixture) PurgeMatching(context.Context, func(string) bool) error {
	a.purges++
	return a.fail
}
func (a *archivePurgeFixture) VerifyNoMatches(context.Context, func(string) bool) error {
	a.verifications++
	return nil
}
func (a *archivePurgeFixture) Close() error { a.closes++; return nil }

func TestWorkspacePurgeIncludesRetiredAndInterruptedArchiveCopies(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	ctx := context.Background()
	r := w.records[cid]
	run := r.Runs[0]
	for _, pending := range []bool{false, true} {
		name := nativeArchiveName("archive-operation")
		path := filepath.Join(w.runRoot(cid, rid), name)
		require.NoError(t, os.MkdirAll(path, 0700))
		if pending {
			run.FrontierArchives = nil
			w.mu.Lock()
			if r.Operations == nil {
				r.Operations = map[string]*Operation{}
			}
			r.Operations["pending"] = &Operation{Action: "origin_restore", Maintenance: &MaintenanceProgress{RunID: rid, SourceSet: "archive-operation", OriginRestore: &OriginRestoreProgress{Phase: "retire native"}}}
			w.mu.Unlock()
		} else {
			run.FrontierArchives = []string{name}
		}
		participant := &archivePurgeFixture{}
		calls := 0
		RegisterResourceWithRuntime("origin_frontier_archive", func(_ context.Context, raw json.RawMessage, deps RuntimeDependencies) (interface{}, error) {
			calls++
			require.Nil(t, deps.Reporter)
			require.Same(t, w.protection, deps.Configuration.HTTPClient.Protection)
			var params struct {
				Path  string
				Cache int `json:"cache_budget_mb"`
			}
			require.NoError(t, json.Unmarshal(raw, &params))
			require.Equal(t, path, params.Path)
			require.Equal(t, 16, params.Cache)
			return participant, nil
		}, ContentMetadataOnly, ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
		t.Cleanup(func() { RegisterResourceWithRuntime("origin_frontier_archive", nil) })
		var destinations []string
		require.NoError(t, w.purgeNativeArchives(ctx, r, run, func(string) bool { return false }, func(phase, destination string) error {
			require.Equal(t, "purging", phase)
			destinations = append(destinations, destination)
			return nil
		}))
		require.Equal(t, 1, calls)
		require.Equal(t, 1, participant.purges)
		require.Equal(t, 1, participant.verifications)
		require.Equal(t, 1, participant.closes)
		require.Same(t, w.protection, participant.policy)
		require.Len(t, destinations, 1)
		participant.fail = errors.New("injected archived storage failure")
		require.ErrorContains(t, w.purgeNativeArchives(ctx, r, run, func(string) bool { return false }, func(string, string) error { return nil }), "archived storage failure")
		require.Equal(t, 1, participant.verifications)
		require.Equal(t, 2, participant.closes)
	}
}
