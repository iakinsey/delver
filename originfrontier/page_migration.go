package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
)

// ImportPrimaryMigrationPage is optional owner-controlled migration wiring.
// Queue and worker messages are unchanged. Callers keep the source quiescent
// and persist their cursor only after every destination shard has committed.
func (q *PagedQueue) ImportPrimaryMigrationPage(ctx context.Context, identity string, page frontier.PrimaryMigrationPage) error {
	if identity == "" || len(identity) > 192 || len(nativeMetadataURLs(identity)) > 0 || page.Scanned < 1 || page.Scanned > 128 || len(page.Records) > page.Scanned {
		return errors.New("bounded primary migration page and stable identity required")
	}
	if q.pageClosing.Load() {
		return ErrClosed
	}
	groups := make([][]readyCommand, len(q.backends))
	terminals := make([][]lifecycleTerminalImport, len(q.backends))
	hydrating := q.nativeURLAccounting.Load()
	uris := make([][]string, len(q.backends))
	seenTerminals := make([]map[string]bool, len(q.backends))
	for _, row := range page.Records {
		if row.ID == 0 {
			return errors.New("primary migration requires a nonzero persisted identity")
		}
		c := row.Candidate
		if hydrating {
			prepared, allowed, err := q.preparePageDiscovery(ctx, c.Request, types.Message{})
			if err != nil {
				return err
			}
			// Eligible primary records supply exact identities, including
			// terminal rows that are not re-enqueued.
			if allowed {
				node := q.ownerIndex(prepared.work.Site)
				uris[node] = append(uris[node], prepared.work.URL)
				if c.Terminal != 0 {
					if seenTerminals[node] == nil {
						seenTerminals[node] = map[string]bool{}
					}
					seenTerminals[node][prepared.work.URL] = true
				}
			}
		}
		// Retain excluded pending work in its ordinary durable page. The
		// workspace imports site exclusions before it can activate workers;
		// restoring a site then wakes the same pending IDs without a cold scan.
		if c.Terminal != 0 {
			if q.options.Lifecycle != nil {
				switch c.State {
				case "completed", "failed", "excluded", "dedup":
				default:
					return fmt.Errorf("unsupported terminal migration state %q", c.State)
				}
				put, allowed, err := q.preparePageDiscovery(ctx, c.Request, types.Message{})
				if err != nil {
					return err
				}
				if allowed {
					put.work.ID = row.ID
					if err := preserveLegacyOrigins(&put.work, c.Origins); err != nil {
						return err
					}
					put.work.Repeated = c.Repeated && !c.NormalPinned
					node := q.ownerIndex(put.work.Site)
					terminals[node] = append(terminals[node], lifecycleTerminalImport{Identity: fmt.Sprintf("legacy-terminal-%d-%x", row.ID, sha256.Sum256([]byte(put.work.URL))), Work: put.work, At: c.Terminal, Failed: c.State == "failed", Excluded: c.State == "excluded", DetailsExpired: c.State == "dedup"})
				}
			}
			continue
		}
		switch c.State {
		case "pending", "reserved", "dispatched", "retry_wait", "trap_parked":
		default:
			return fmt.Errorf("unsupported active migration state %q", c.State)
		}
		// Legacy retry_wait stores the completed attempt; activation increments
		// it only when its due index is promoted. Native delayed pages already
		// represent that next attempt, so perform the transition exactly once
		// from the immutable migration source.
		if c.Request.Attempt < 0 {
			return errors.New("negative migrated HTTP attempt")
		}
		if c.State == "retry_wait" {
			if c.Request.Attempt == math.MaxInt {
				return errors.New("migrated HTTP attempt overflow")
			}
			c.Request.Attempt++
			c.Request.RequestID = ""
			c.Request.FrontierGeneration = ""
			c.Request.QueuedAt = 0
		}
		put, allowed, err := q.preparePageDiscovery(ctx, c.Request, types.Message{})
		if err != nil {
			return err
		}
		if !allowed {
			continue
		}
		put.work.ID = row.ID
		if err := preserveLegacyOrigins(&put.work, c.Origins); err != nil {
			return err
		}
		put.work.Repeated = c.Repeated && !c.NormalPinned
		put.work.ReadyAt = c.NextAttempt
		put.work.Retry = c.Request.Attempt > 0
		clean, drop, _, err := SanitizeCapturedWork(put.work, q.options.Policy)
		if err != nil {
			return err
		}
		if drop {
			continue
		}
		if c.State == "reserved" || c.State == "dispatched" {
			var metadata readyRequestMetadata
			if clean.Extra != "" {
				if e := json.Unmarshal([]byte(clean.Extra), &metadata); e != nil {
					return e
				}
			}
			metadata.BudgetPrepaid = true
			raw, e := json.Marshal(metadata)
			if e != nil {
				return e
			}
			clean.Extra = string(raw)
		}
		put.work = clean
		node := q.ownerIndex(put.work.Site)
		groups[node] = append(groups[node], put)
	}
	finished := make(chan error, len(groups))
	started := 0
	for node, group := range groups {
		if len(group) == 0 && len(uris[node]) == 0 && len(terminals[node]) == 0 {
			continue
		}
		started++
		go func(node int, group []readyCommand) {
			if len(uris[node]) > 0 {
				backend, ok := q.backends[node].(*SpinePageBackend)
				if !ok {
					finished <- errors.New("native receipt hydration requires native ownership")
					return
				}
				if err := backend.Store.hydrateMigrationScheduling(ctx, uris[node], seenTerminals[node]); err != nil {
					finished <- err
					return
				}
			}
			if len(terminals[node]) > 0 {
				backend, ok := q.backends[node].(*SpinePageBackend)
				if !ok {
					finished <- errors.New("terminal migration requires native ownership")
					return
				}
				if err := backend.Store.importLifecycleTerminals(ctx, terminals[node]); err != nil {
					finished <- err
					return
				}
			}
			if len(group) == 0 {
				finished <- nil
				return
			}
			work := make([]Work, len(group))
			var refs []string
			for n, put := range group {
				work[n] = put.work
				refs = append(refs, put.work.URL, put.work.Source, put.work.Scope)
			}
			_, err := q.backends[node].Append(ctx, fmt.Sprintf("migration/%s/shard-%d", identity, node), work)
			if err == nil {
				err = q.options.Policy.GuardMany(refs, func() error { return q.owners[node].call(ctx, readyCommand{kind: "remember_pending", puts: group}).err })
			}
			finished <- err
		}(node, group)
	}
	var err error
	for n := 0; n < started; n++ {
		err = errors.Join(err, <-finished)
	}
	q.signal()
	return err
}

// Numeric provenance is administrative metadata, not a worker message field.
// Keep the original IDs exactly through primary migration and future revisits.
func preserveLegacyOrigins(work *Work, origins []int64) error {
	if len(origins) == 0 {
		return nil
	}
	if len(origins) > 128 {
		return errors.New("legacy provenance exceeds supported bound")
	}
	var metadata readyRequestMetadata
	if work.Extra != "" {
		if e := json.Unmarshal([]byte(work.Extra), &metadata); e != nil {
			return e
		}
	}
	seen := map[int64]bool{}
	for _, id := range metadata.SourceOrigins {
		seen[id] = true
	}
	for _, id := range origins {
		if id < 1 {
			return errors.New("invalid legacy provenance identity")
		}
		if !seen[id] {
			metadata.SourceOrigins = append(metadata.SourceOrigins, id)
			seen[id] = true
		}
	}
	if len(metadata.SourceOrigins) > 128 {
		return errors.New("combined legacy provenance exceeds supported bound")
	}
	raw, e := json.Marshal(metadata)
	if e == nil {
		work.Extra = string(raw)
	}
	return e
}
