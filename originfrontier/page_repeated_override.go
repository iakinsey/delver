package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

func (q *PagedQueue) SetFamilyExempt(ctx context.Context, id string, exempt bool) error {
	_, _, err := q.SetRepeatedOwnerExemption(ctx, id, exempt)
	return err
}

// The workspace's existing operation record checkpoints this packed shard/page
// cursor. One call visits at most one active page (128 requests), never URL
// history. Completed deliveries and traversal metadata retain their identities.
func (q *PagedQueue) ReclassifyRepeatedFamilyPage(ctx context.Context, id string, exempt bool, cursor int64) (next int64, scanned, changed int, done bool, err error) {
	started := time.Now()
	defer func() {
		if controller := q.controller.Load(); controller != nil {
			controller.Measure("frontier_maintenance_pass", time.Since(started))
			controller.Measure("frontier_family_override_routing", time.Since(started))
		}
	}()
	next = cursor
	if cursor < 0 || uint64(cursor)>>56 > 8 {
		err = errors.New("invalid family routing cursor")
		return
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return
	}
	node := int(uint64(cursor) >> 56)
	if node >= len(sources) {
		done = true
		return
	}
	if node >= len(q.owners) {
		err = errors.New("resident class owner unavailable")
		return
	}
	family, err := q.inspectRepeatedFamily(ctx, id)
	if err != nil {
		return
	}
	settings := repetition.Default()
	if q.options.RepeatedPages != nil {
		settings = *q.options.RepeatedPages
	}
	if family.Exempt != exempt {
		err = errors.New("family override changed during routing")
		return
	}
	if family.Epoch != repetition.SettingsEpoch(settings) {
		// Old measurements cannot classify work under different thresholds.
		// The override is still retained for future compatible observations;
		// there is no current-epoch source membership to reclassify here.
		next, done = int64(len(sources))<<56, true
		return
	}
	epoch := repetition.SettingsEpoch(settings)
	memo := map[string]frontier.HostRouting{}
	choose := func(w Work) (bool, bool, error) {
		if !w.Repeated && !w.RepeatedExempt || w.Source == "" {
			return w.Repeated, w.RepeatedExempt, nil
		}
		u, err := url.Parse(w.Source)
		if err != nil || u.Hostname() == "" {
			return w.Repeated, w.RepeatedExempt, nil
		}
		canonical := site.Key(w.Source)
		routing, found := memo[canonical]
		if !found {
			store := sources[q.options.Layout.Owner(canonical)].Store
			view, err := store.acquireSpineView(true)
			if err != nil {
				return false, false, err
			}
			raw, err := (spineEvidenceReader{store: store, view: view}).Get(ctx, []byte("native/repeated-host-routing/"+canonical))
			view.reader.release()
			if errors.Is(err, codec.ErrNotFound) {
				routing = frontier.HostRouting{Format: 1, Epoch: epoch}
			} else if err != nil {
				return false, false, err
			} else if err := json.Unmarshal(raw, &routing); err != nil {
				return false, false, err
			}
			if routing.Format != 1 || len(routing.Hosts) > 1000 {
				return false, false, errors.New("invalid bounded source membership")
			}
			memo[canonical] = routing
		}
		if routing.Epoch != epoch || routing.Hosts[strings.ToLower(u.Hostname())] != id {
			return w.Repeated, w.RepeatedExempt, nil
		}
		if exempt {
			return false, true, nil
		}
		if w.RepeatedExempt && settings.Mode == "deprioritize" {
			return true, false, nil
		}
		return w.Repeated, w.RepeatedExempt, nil
	}
	after := uint64(cursor) & ((1 << 56) - 1)
	progress, err := sources[node].Store.ReclassifyPendingPage(ctx, after, choose)
	if errors.Is(err, errReadyCacheChanged) {
		// Concurrent cleanup changed this page. Keep the durable seek cursor
		// unchanged and retry from the same committed state next turn.
		err = nil
		return
	}
	if err != nil {
		return
	}
	if progress.Changed > 0 {
		if err = q.owners[node].call(ctx, readyCommand{kind: "invalidate_pending"}).err; err != nil {
			return
		}
		q.signal()
	}
	scanned, changed = progress.Scanned, progress.Changed
	if progress.Done {
		next = int64(node+1) << 56
		done = node+1 == len(sources)
	} else {
		next = int64(uint64(node)<<56 | progress.Cursor)
	}
	return
}
