package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// The transport keeps the ordinary report.Writer contract. Header receipts
// and redirect edges commit synchronously at the same boundary as before,
// using the authoritative native owner instead of a duplicate SQL URL table.
type nativeHTTPReporter struct {
	queue  *PagedQueue
	unbind func()
}

var _ report.Writer = (*nativeHTTPReporter)(nil)

func (w *nativeHTTPReporter) Response(ctx context.Context, uri string, status int) error {
	if status < 100 || status > 599 {
		return nil
	}
	canonical, _, err := report.Normalize(uri)
	if err != nil {
		return err
	}
	if err = w.queue.options.Policy.Check(canonical); err != nil {
		return err
	}
	return w.commit(ctx, w.queue.ownerIndex(site.Key(canonical)), NativeEffects{AccountURLs: true, Visited: []string{canonical}})
}

func (w *nativeHTTPReporter) Discover(ctx context.Context, urls []report.URL) error {
	groups := make([][]report.URL, len(w.queue.backends))
	for _, edge := range urls {
		uri, _, err := report.Normalize(edge.URI)
		if err != nil {
			continue
		}
		blocked := false
		for _, ref := range []string{uri, edge.Origin} {
			if ref == "" {
				continue
			}
			if err = w.queue.options.Policy.Check(ref); errors.Is(err, protection.ErrBlocked) {
				blocked = true
				break
			} else if err != nil {
				return err
			}
		}
		if blocked {
			continue
		}
		edge.URI = uri
		owner := w.queue.ownerIndex(site.Key(uri))
		groups[owner] = append(groups[owner], edge)
		if len(groups[owner]) == 128 {
			if err = w.commit(ctx, owner, NativeEffects{AccountURLs: true, Edges: groups[owner]}); err != nil {
				return err
			}
			groups[owner] = nil
		}
	}
	for owner, edges := range groups {
		if len(edges) > 0 {
			if err := w.commit(ctx, owner, NativeEffects{AccountURLs: true, Edges: edges}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *nativeHTTPReporter) commit(ctx context.Context, owner int, input NativeEffects) error {
	q := w.queue
	if q.pageClosing.Load() {
		return ErrClosed
	}
	if !q.nativeURLAccounting.Load() {
		return errors.New("native URL accounting is not ready")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return err
	}
	if q.options.SynchronousGraph && len(input.Edges) > 0 {
		if err := q.reportReceiver.Load().CommitNativeRawEdges(ctx, input.Edges); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	input.Identity = fmt.Sprintf("http-fact-%x", digest)
	_, err = sources[owner].Store.CommitEffects(ctx, input)
	if err == nil {
		q.signalReports()
	}
	return err
}
