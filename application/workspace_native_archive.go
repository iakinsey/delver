package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/iakinsey/delver/config"
)

func nativeArchiveName(operation string) string {
	return fmt.Sprintf("frontier-archive-%x", sha256.Sum256([]byte(operation)))
}

func (w *Workspace) purgeNativeArchives(ctx context.Context, r *CrawlRecord, run CrawlRun, match func(string) bool, setPhase func(string, string) error) error {
	names := map[string]bool{}
	for _, name := range run.FrontierArchives {
		names[name] = true
	}
	var pending []string
	w.mu.Lock()
	for _, op := range r.Operations {
		if op.Action != "origin_restore" || op.Maintenance == nil || op.Maintenance.RunID != run.ID || op.Maintenance.OriginRestore == nil || op.Maintenance.SourceSet == "" {
			continue
		}
		phase := op.Maintenance.OriginRestore.Phase
		if phase == "retire native" || phase == "activate" || phase == "completed" {
			name := nativeArchiveName(op.Maintenance.SourceSet)
			pending = append(pending, name)
		}
	}
	w.mu.Unlock()
	for _, name := range pending {
		if _, err := os.Lstat(filepath.Join(w.runRoot(r.ID, run.ID), name)); err == nil {
			names[name] = true
		}
	}
	for name := range names {
		if !validFrontierArchiveName(name) {
			return fmt.Errorf("invalid retired frontier reference")
		}
		path := filepath.Join(w.runRoot(r.ID, run.ID), name)
		if err := ownedContentPath(w.runRoot(r.ID, run.ID), path); err != nil {
			return err
		}
		if err := setPhase("purging", r.ID+"/"+run.ID+"/resource/"+name); err != nil {
			return err
		}
		registryMutex.RLock()
		factory := resourceFactories["origin_frontier_archive"]
		registryMutex.RUnlock()
		if factory == nil {
			return fmt.Errorf("native archive cleanup constructor is not registered")
		}
		params, _ := json.Marshal(map[string]interface{}{"Path": path, "cache_budget_mb": 16})
		cfg := config.Config{}
		cfg.HTTPClient.Protection = w.protection
		resource, err := factory(ctx, params, RuntimeDependencies{Configuration: cfg})
		if err != nil {
			return err
		}
		closer, ok := resource.(io.Closer)
		if !ok {
			return fmt.Errorf("retired frontier cleanup does not declare lifetime ownership")
		}
		participant, ok := resource.(ProtectionParticipant)
		if !ok {
			closer.Close()
			return fmt.Errorf("retired frontier lacks enforcement and deletion support")
		}
		participant.SetProtection(w.protection)
		if err = participant.PurgeMatching(ctx, match); err == nil {
			err = participant.VerifyNoMatches(ctx, match)
		}
		err = errors.Join(err, closer.Close())
		if err != nil {
			return err
		}
	}
	return nil
}

// Retired metadata stays owned and purgeable, including profiles that the
// legacy aggregate format cannot represent. A directory rename avoids another
// database-sized copy and frees the active location for a later migration.
func (w *Workspace) finishNativeOriginRestore(ctx context.Context, r *CrawlRecord, op *Operation, run CrawlRun, cfg config.Config, native json.RawMessage, progress *MaintenanceProgress, index int) error {
	if progress.OriginRestore == nil || !progress.OriginRestore.HistoryVerified {
		return fmt.Errorf("verified reverse projection required before retirement")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.protection.DestinationDigest() != progress.RulesDigest {
		return fmt.Errorf("protection changed before native retirement")
	}
	root := w.runRoot(r.ID, run.ID)
	var params struct{ Path string }
	if err := json.Unmarshal(native, &params); err != nil {
		return err
	}
	if params.Path != filepath.Join(root, "origin-frontier") {
		return fmt.Errorf("retirement requires the owned native frontier location")
	}
	name := nativeArchiveName(progress.SourceSet)
	raw, _ := json.Marshal(map[string]interface{}{"Path": filepath.Join(root, name), "Source": params.Path, "Operation": progress.SourceSet, "cache_budget_mb": run.Definition.RequestQueueCacheMB})
	registryMutex.RLock()
	factory := resourceFactories["origin_frontier_archive"]
	registryMutex.RUnlock()
	if factory == nil {
		return fmt.Errorf("native archive constructor is not registered")
	}
	resource, err := factory(ctx, raw, RuntimeDependencies{Configuration: cfg})
	if err != nil {
		return err
	}
	closer, ok := resource.(io.Closer)
	if !ok {
		return fmt.Errorf("native archive does not declare lifetime ownership")
	}
	defer closer.Close()
	retirer, ok := resource.(interface{ Retire(context.Context) error })
	if !ok {
		return fmt.Errorf("native archive does not declare closed retirement support")
	}
	if err = retirer.Retire(ctx); err != nil {
		return err
	}
	if err = closer.Close(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if w.protection.DestinationDigest() != progress.RulesDigest {
		return fmt.Errorf("protection changed during native retirement")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Runs[index].ID != run.ID || r.Runs[index].FrontierMigration != op.ID {
		return fmt.Errorf("reverse projection identity changed")
	}
	old := r.Runs[index]
	archives := append([]string(nil), old.FrontierArchives...)
	found := false
	for _, prior := range archives {
		found = found || prior == name
	}
	if !found {
		archives = append(archives, name)
	}
	r.Runs[index].FrontierArchives = archives
	r.Runs[index].FrontierBackend = ""
	r.Runs[index].FrontierMigration = ""
	progress.Phase, progress.Complete = "completed", true
	progress.OriginRestore.Phase = "completed"
	saved := *progress
	state := *progress.OriginRestore
	state.HashState = append([]byte(nil), state.HashState...)
	saved.OriginRestore = &state
	prior := op.Maintenance
	op.Maintenance = &saved
	if err = w.saveLocked(); err != nil {
		r.Runs[index] = old
		op.Maintenance = prior
		return err
	}
	return nil
}
