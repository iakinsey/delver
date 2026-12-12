package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

// Inspection borrows immutable committed views. It never enters the owner
// mailbox, runs a detector, or scans retained URL history.
func (q *PagedQueue) inspectEvidencePage(ctx context.Context, prefix, after []byte) ([]codec.Record, error) {
	sources, err := q.NativeReportSources()
	if err != nil {
		return nil, err
	}
	rows := make([]codec.Record, 0, len(sources)*128)
	for _, source := range sources {
		view, e := source.Store.acquireSpineView(true)
		if e != nil {
			return nil, e
		}
		page, e := (spineEvidenceReader{store: source.Store, view: view}).Scan(ctx, prefix, after, 128)
		view.reader.release()
		if e != nil {
			return nil, e
		}
		rows = append(rows, page...)
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
	if len(rows) > 128 {
		rows = rows[:128]
	}
	for i := 1; i < len(rows); i++ {
		if bytes.Equal(rows[i-1].Key, rows[i].Key) {
			return nil, errors.New("duplicate evidence ownership")
		}
	}
	return rows, nil
}
func (q *PagedQueue) inspectRepeatedFamily(ctx context.Context, id string) (repetition.FamilyState, error) {
	sources, err := q.NativeReportSources()
	if err != nil {
		return repetition.FamilyState{}, err
	}
	store := sources[int(q.options.Layout.Owners[RepeatedFamilyBucket(id)])].Store
	view, err := store.acquireSpineView(true)
	if err != nil {
		return repetition.FamilyState{}, err
	}
	defer view.reader.release()
	return codec.ReadRepeatedOwnerState(ctx, spineEvidenceReader{store: store, view: view}, id)
}
func (q *PagedQueue) inspectRepeatedSite(ctx context.Context, site string) (repetition.SiteState, error) {
	sources, err := q.NativeReportSources()
	if err != nil {
		return repetition.SiteState{}, err
	}
	store := sources[q.options.Layout.Owner(site)].Store
	view, err := store.acquireSpineView(true)
	if err != nil {
		return repetition.SiteState{}, err
	}
	defer view.reader.release()
	raw, err := (spineEvidenceReader{store: store, view: view}).Get(ctx, []byte("repeated/site/"+site))
	if err != nil {
		return repetition.SiteState{}, err
	}
	var state repetition.SiteState
	err = json.Unmarshal(raw, &state)
	return state, err
}
func (q *PagedQueue) RepeatedPages(ctx context.Context, query, after string, limit int) (frontier.RepeatedView, error) {
	out := frontier.RepeatedView{Families: []repetition.Family{}, Hosts: []repetition.Host{}, Coverage: map[string]int64{}}
	if len(query) > 253 || len(after) > 260 {
		return out, errors.New("family query or cursor too long")
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	settings := repetition.Default()
	if q.options.RepeatedPages != nil {
		settings = *q.options.RepeatedPages
	}
	out.Mode = settings.Mode
	if receiver := q.reportReceiver.Load(); receiver != nil {
		var err error
		out.Revision, err = receiver.RepeatedRevision(ctx)
		if err != nil {
			return out, err
		}
	}
	query = strings.ToLower(strings.TrimSpace(query))
	prefix := "native/repeated-event-mode/"
	siteQuery := query != "" && !(len(query) >= 8 && strings.Trim(query, "0123456789abcdef") == "")
	cursor := after
	if siteQuery {
		prefix = "repeated/site/"
		cursor = strings.TrimPrefix(after, "site:")
	} else if strings.HasPrefix(after, "site:") {
		return out, errors.New("family cursor does not match query")
	}
	var seek []byte
	if cursor != "" {
		seek = []byte(prefix + cursor)
	}
	rows, err := q.inspectEvidencePage(ctx, []byte(prefix), seek)
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	appendFamily := func(id string) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		f, e := q.inspectRepeatedFamily(ctx, id)
		if errors.Is(e, codec.ErrNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		if e = q.options.Policy.Check(f.Representative); errors.Is(e, protection.ErrBlocked) {
			return nil
		} else if e != nil {
			return e
		}
		if f.Epoch != repetition.SettingsEpoch(settings) {
			f.Confirmed = false
		}
		observations, unavailable, e := codec.LegacyRepeatedCoverage(ctx, f)
		if e != nil {
			return e
		}
		if observations > 0 {
			out.Coverage["legacy_window_observations"] += observations
			out.Coverage["legacy_window_profiles_available"] += observations - unavailable
			out.Coverage["legacy_window_profiles_unavailable"] += unavailable
		}
		out.Families = append(out.Families, f.Family)
		return nil
	}
	consumed := 0
	for _, row := range rows {
		if len(out.Families) >= limit {
			break
		}
		consumed++
		id := strings.TrimPrefix(string(row.Key), prefix)
		out.After = id
		if siteQuery {
			out.After = "site:" + id
			if !strings.Contains(id, query) {
				continue
			}
			state, e := q.inspectRepeatedSite(ctx, id)
			if errors.Is(e, codec.ErrNotFound) {
				continue
			}
			if e != nil {
				return out, e
			}
			if state.Epoch != repetition.SettingsEpoch(settings) {
				continue
			}
			if e = q.options.Policy.Check(state.URI); errors.Is(e, protection.ErrBlocked) {
				continue
			} else if e != nil {
				return out, e
			}
			for _, o := range state.Window {
				if o.Family != "" && len(out.Families) < limit {
					if e = appendFamily(o.Family); e != nil {
						return out, e
					}
				}
			}
		} else {
			if query != "" && !strings.Contains(id, query) {
				continue
			}
			if err = appendFamily(id); err != nil {
				return out, err
			}
		}
	}
	if consumed == len(rows) && len(rows) < 128 {
		out.After = ""
	}
	return out, nil
}
func (q *PagedQueue) RepeatedMembers(ctx context.Context, family, query, after string, limit int) (frontier.RepeatedMembers, error) {
	out := frontier.RepeatedMembers{Hosts: []repetition.Host{}}
	if len(family) != 64 || len(query) > 253 || len(after) > 253 {
		return out, errors.New("invalid family member query")
	}
	limit = min(100, max(1, limit))
	query = strings.ToLower(query)
	prefix := "repeated/member/" + family + "/"
	var seek []byte
	if after != "" {
		seek = []byte(prefix + after)
	}
	rows, err := q.inspectEvidencePage(ctx, []byte(prefix), seek)
	if err != nil {
		return out, err
	}
	settings := repetition.Default()
	if q.options.RepeatedPages != nil {
		settings = *q.options.RepeatedPages
	}
	consumed := 0
	for _, row := range rows {
		if len(out.Hosts) >= limit {
			break
		}
		consumed++
		name := strings.TrimPrefix(string(row.Key), prefix)
		out.After = name
		if !strings.Contains(name, query) {
			continue
		}
		h, e := q.inspectRepeatedSite(ctx, name)
		if errors.Is(e, codec.ErrNotFound) {
			continue
		}
		if e != nil {
			return out, e
		}
		if h.Epoch != repetition.SettingsEpoch(settings) {
			continue
		}
		if e = q.options.Policy.Check(h.URI); errors.Is(e, protection.ErrBlocked) {
			continue
		} else if e != nil {
			return out, e
		}
		count := 0
		for _, o := range h.Window {
			if o.Family == family {
				count++
			}
		}
		if count > 0 {
			h.FamilyObservations = count
			out.Hosts = append(out.Hosts, h.Host)
		}
	}
	if consumed == len(rows) && len(rows) < 128 {
		out.After = ""
	}
	return out, nil
}
