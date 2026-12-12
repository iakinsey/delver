package crawler

import (
	"context"
	"fmt"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// Backlog transfers one bounded page from the retired database. Native fetch
// selection never calls it or waits for it. Source ownership is released only
// after the destination's ordinary durable discovery path returns successfully.
type Backlog struct {
	Source   *frontier.MigrationSource
	Target   DiscoveryTarget
	Capacity interface {
		Counts() (map[string]int64, error)
	}
	Limit int
	// Refill credits are conservative, local to this serialized worker, and
	// reset on restart. Durable source ownership never depends on them.
	completionBaseline  bool
	completionHighWater int64
	replacementCredits  int
	scanHint            int // rebuildable lookahead, never an admission limit or cursor
	controller          *flow.Controller
}

func (b *Backlog) OnMessage(m types.Message) (interface{}, error) {
	return b.OnMessageContext(context.Background(), m)
}
func (b *Backlog) OnMessageContext(ctx context.Context, _ types.Message) (interface{}, error) {
	at := time.Now()
	worked := false
	defer func() {
		if b.controller != nil {
			elapsed := time.Since(at)
			b.controller.Measure("frontier_maintenance_pass", elapsed)
			if worked {
				b.controller.Measure("frontier_legacy_handoff", elapsed)
			}
		}
	}()
	if b.Source == nil {
		return nil, nil
	}
	reclaimAt := time.Now()
	reclaimedBefore := b.Source.ReclamationStats().ReclaimedBytes
	reclaimed, reclaimErr := b.Source.ReclaimObsolete(ctx, reclaimAt)
	if reclaimed && b.controller != nil {
		b.controller.Measure("frontier_legacy_reclamation", time.Since(reclaimAt))
		b.controller.Counter("frontier_legacy_reclamation_passes", 1)
		b.controller.Counter("frontier_legacy_reclaimed_bytes", max(0, b.Source.ReclamationStats().ReclaimedBytes-reclaimedBefore))
		if reclaimErr != nil {
			b.controller.Counter("frontier_legacy_reclamation_errors", 1)
		}
	}
	if reclaimErr != nil {
		return nil, reclaimErr
	}
	if err := b.Source.DrainRestoredDiscoveries(ctx, 128); err != nil {
		return nil, err
	}
	deferred, err := b.Source.DeferredCount(ctx)
	if err != nil || deferred == 0 {
		return nil, err
	}
	counts, err := b.Capacity.Counts()
	if err != nil {
		return nil, err
	}
	// Limit is a migration bulk-fill target, not a configured request limit.
	// Fresh discovery can keep the native cold backlog above it indefinitely.
	// Let each newly completed native record replace at most one legacy record;
	// never use old completions or an unbounded accumulated burst as capacity.
	completed := max(int64(0), counts["completed"])
	if !b.completionBaseline {
		b.completionBaseline = true
		b.completionHighWater = completed
	}
	if completed > b.completionHighWater {
		earned := min(int64(128), completed-b.completionHighWater)
		b.replacementCredits = min(128, b.replacementCredits+int(earned))
		b.completionHighWater = completed
	}
	capacity := b.Limit - int(counts["pending_and_active"])
	replacement := capacity <= 0
	if replacement {
		capacity = b.replacementCredits
	} else {
		b.replacementCredits = 0
	}
	if capacity <= 0 {
		return nil, nil
	}
	bounded, native := b.Target.(interface {
		DiscoverMigrationPage(context.Context, []message.FetcherRequest, int) (int, int, error)
	})
	readLimit := min(128, capacity)
	if native {
		hint := b.scanHint
		if hint == 0 {
			hint = 128
		}
		readLimit = min(128, max(readLimit, hint))
	}
	page, err := b.Source.ReadStagedMigrationPage(ctx, "", readLimit)
	if err != nil || len(page.Entries) == 0 {
		return nil, err
	}
	worked = true
	requests := make([]message.FetcherRequest, 0, len(page.Entries))
	positions := make([]int, 0, len(page.Entries))
	for i, entry := range page.Entries {
		if !entry.TrapExcluded {
			requests = append(requests, entry.Request)
			positions = append(positions, i)
		}
	}
	admitted := 0
	consumed := len(requests)
	if len(requests) > 0 {
		if native {
			consumed, admitted, err = bounded.DiscoverMigrationPage(ctx, requests, min(128, capacity))
		} else {
			admitted, err = b.Target.Discover(ctx, requests, false)
		}
		if consumed < 0 || consumed > len(requests) || admitted < 0 || admitted > min(consumed, capacity) {
			return nil, fmt.Errorf("invalid backlog discovery admission count: %d for %d requests", admitted, len(requests))
		}
	}
	if replacement {
		// Only added work occupies replacement capacity. Known destinations,
		// policy-filtered records and parked trap work must not consume a
		// fetch completion merely to retire obsolete staging. The input pass
		// remains bounded by 128 input rows. Native prefiltering can examine
		// duplicates without requiring a separate admission credit per row.
		b.replacementCredits -= admitted
	}
	// Charge committed destination ownership before the source acknowledgment.
	// If that acknowledgment fails, its idempotent replay may report zero new
	// work; waiting until afterward would incorrectly preserve spent capacity.
	if err != nil {
		return nil, err
	}
	if consumed < len(requests) {
		// Preserve excluded entries preceding the next unconsumed request:
		// their ordinary parked-work acknowledgment remains source-owned.
		page.Entries = page.Entries[:positions[consumed]]
		if len(page.Entries) == 0 {
			return nil, nil
		}
		page.Cursor = page.Entries[len(page.Entries)-1].Key
	}
	if err = b.Source.AckStagedMigrationPage(ctx, page); err != nil {
		return nil, err
	}
	if native {
		// Retain wide lookahead through duplicate/parked prefixes. When
		// nearly every record is new, avoid decoding the same large tail
		// repeatedly just to spend one completion credit. A change in the
		// prefix grows the bounded lookahead again without scanning history.
		b.scanHint = min(128, max(1, 2*len(page.Entries)))
	}
	if b.controller != nil {
		b.controller.Counter("frontier_legacy_handoff_records", int64(len(page.Entries)))
	}
	return nil, nil
}
func (b *Backlog) OnComplete()                               {}
func (b *Backlog) SetFlow(c *flow.Controller, _ flow.Policy) { b.controller = c }
