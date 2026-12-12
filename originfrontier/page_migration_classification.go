package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

// Migration runs with inactive workers. Reconcile only active pages against
// imported evidence, preserving unknown history and independent provenance.
func (q *PagedQueue) ReconcileImportedClassificationsPage(ctx context.Context, cursor int64) (next int64, scanned, changed int, done bool, err error) {
	next = cursor
	if cursor < 0 || uint64(cursor)>>56 > 8 {
		err = errors.New("invalid classification migration cursor")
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
	settings := repetition.Default()
	if q.options.RepeatedPages != nil {
		settings = *q.options.RepeatedPages
	}
	epoch := repetition.SettingsEpoch(settings)
	type routingValue struct {
		found bool
		value frontier.HostRouting
	}
	routings := map[string]routingValue{}
	families := map[string]repetition.Family{}
	choose := func(w Work) (bool, bool, error) {
		if !w.Repeated && !w.RepeatedExempt {
			return false, false, nil
		}
		if settings.Mode != "deprioritize" {
			return false, true, nil
		}
		u, e := url.Parse(w.Source)
		if e != nil || u.Hostname() == "" {
			return w.Repeated, w.RepeatedExempt, nil
		}
		canonical := site.Key(w.Source)
		r, ok := routings[canonical]
		if !ok {
			store := sources[q.options.Layout.Owner(canonical)].Store
			view, e := store.acquireSpineView(true)
			if e != nil {
				return false, false, e
			}
			raw, e := (spineEvidenceReader{store: store, view: view}).Get(ctx, []byte("native/repeated-host-routing/"+canonical))
			view.reader.release()
			if e == nil {
				r.found = true
				e = json.Unmarshal(raw, &r.value)
			} else if errors.Is(e, codec.ErrNotFound) {
				e = nil
			}
			if e != nil {
				return false, false, e
			}
			routings[canonical] = r
		}
		if !r.found {
			return w.Repeated, w.RepeatedExempt, nil
		}
		if r.value.Format != 1 || len(r.value.Hosts) > 1000 {
			return false, false, errors.New("invalid bounded imported routing")
		}
		id := r.value.Hosts[strings.ToLower(u.Hostname())]
		if r.value.Epoch != epoch || id == "" {
			return false, true, nil
		}
		f, ok := families[id]
		if !ok {
			state, e := q.inspectRepeatedFamily(ctx, id)
			if errors.Is(e, codec.ErrNotFound) {
				return false, true, nil
			}
			if e != nil {
				return false, false, e
			}
			f = state.Family
			families[id] = f
		}
		if f.Epoch != epoch || !f.Confirmed || f.Exempt {
			return false, true, nil
		}
		return true, false, nil
	}
	progress, err := sources[node].Store.ReclassifyPendingPage(ctx, uint64(cursor)&((1<<56)-1), choose)
	if errors.Is(err, errReadyCacheChanged) {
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
