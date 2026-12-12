package application

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/iakinsey/delver/protection"
)

// Historical assessment blocks each site immediately, but holds physical scans
// until its read phase finishes. The ordinary cleanup loop then coalesces the
// already waiting incidents. Neither rule decisions nor incident identities change.
type protectionCleanupControl struct {
	mu      sync.Mutex
	readers int
	cancel  context.CancelFunc
	done    chan struct{}
}

func (w *Workspace) holdProtectionCleanup(ctx context.Context) (func(), error) {
	c := &w.protectionCleanup
	c.mu.Lock()
	c.readers++
	done := c.done
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.Lock()
			c.readers--
			c.mu.Unlock()
		})
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (w *Workspace) startProtectionCleanup() (context.Context, func(), bool) {
	c := &w.protectionCleanup
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readers != 0 || c.done != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(w.ctx)
	c.cancel = cancel
	c.done = make(chan struct{})
	done := c.done
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			cancel()
			c.mu.Lock()
			c.cancel = nil
			c.done = nil
			close(done)
			c.mu.Unlock()
		})
	}, true
}

func (w *Workspace) purgeIncident(ctx context.Context, i protection.Incident) error {
	return w.purgeIncidents(ctx, []protection.Incident{i})
}

// Only physical deletion is shared. Each member retains its own immutable
// propagation targets, graph revision, rule, location, and reporting record.
// A restart can safely retry the remaining ordinary incidents individually.
func (w *Workspace) purgeIncidents(parent context.Context, pending []protection.Incident) error {
	if len(pending) == 0 {
		return nil
	}
	ids := make([]string, len(pending))
	for n, incident := range pending {
		ids[n] = incident.ID
	}
	ctx, finish, err := w.protection.PurgeGroupContext(parent, ids)
	if err != nil {
		return err
	}
	defer finish()
	members := make([]protection.Incident, 0, len(pending))
	for _, incident := range pending {
		if len(pending) > 1 && incident.Kind != "restricted" {
			return fmt.Errorf("only restricted incidents can share a cleanup pass")
		}
		incident, err = w.captureProtectionTargets(ctx, incident)
		if err != nil {
			return err
		}
		members = append(members, incident)
	}
	leader := members[0]
	if len(members) > 1 {
		leader.Progress = map[string]string{"targets": "captured"}
		leader.Targets = nil
		seen := map[string]bool{}
		for n := range members {
			member := &members[n]
			for _, target := range member.Targets {
				if !seen[target.Site] {
					seen[target.Site] = true
					leader.Targets = append(leader.Targets, target)
				}
			}
			member.State = "running"
			member.Error = ""
			member.Progress = map[string]string{"targets": "captured", "cleanup_leader": leader.ID}
			if err := w.protection.SetIncident(*member); err != nil {
				return err
			}
		}
	}
	persist := func(progress protection.Incident) error {
		own := members[0]
		own.State, own.Error, own.Progress, own.Cleanup = progress.State, progress.Error, progress.Progress, progress.Cleanup
		if len(members) > 1 {
			own.Progress["cleanup_leader"] = leader.ID
		}
		own.Entries = progress.Entries
		return w.protection.SetIncident(own)
	}
	if err := w.executeProtectionPurge(ctx, leader, persist); err != nil {
		return err
	}
	completed, err := w.protection.PrivateIncident(leader.ID)
	if err != nil {
		return err
	}
	for _, member := range members[1:] {
		member.State, member.Error, member.Cleanup = completed.State, completed.Error, completed.Cleanup
		member.Progress = make(map[string]string, len(completed.Progress)+1)
		for key, value := range completed.Progress {
			member.Progress[key] = value
		}
		member.Progress["cleanup_leader"] = leader.ID
		if err = w.protection.SetIncident(member); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) recordProtectionCleanupError(pending []protection.Incident, err error) {
	for _, incident := range pending {
		if latest, e := w.protection.PrivateIncident(incident.ID); e == nil {
			incident = latest
		}
		if incident.State == "cancelled" || incident.State == "completed" || incident.State == "waiting_for_recovery" {
			continue
		}
		incident.State, incident.Error = "failed", err.Error()
		// A newer protection revision invalidates an old rewrite, but its
		// captured cleanup targets remain valid. Retry through the existing
		// pending loop instead of leaving a permanently failed source prefix.
		if errors.Is(err, context.Canceled) || errors.Is(err, protection.ErrCancelled) || errors.Is(err, protection.ErrChanged) || w.ctx.Err() != nil {
			incident.State, incident.Error = "pending", ""
		}
		_ = w.protection.SetIncident(incident)
	}
}

func (w *Workspace) protectionCleanupRunning() bool {
	w.protectionCleanup.mu.Lock()
	defer w.protectionCleanup.mu.Unlock()
	return w.protectionCleanup.done != nil
}
