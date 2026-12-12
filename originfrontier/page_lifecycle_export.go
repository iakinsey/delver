package originfrontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type lifecycleExportCursor struct {
	Shard int
	After string
}
type lifecycleExport struct {
	base   *WorkExport
	cursor lifecycleExportCursor
}

// OpenTerminalRestoreSnapshot pins the same quiescent owner views as ordinary
// work export. History is streamed in bounded pages, not materialized in RAM.
func (q *PagedQueue) OpenTerminalRestoreSnapshot(ctx context.Context, after string) (frontier.NativeTerminalRestoreReader, error) {
	cursor := lifecycleExportCursor{}
	if after != "" {
		if err := json.Unmarshal([]byte(after), &cursor); err != nil {
			return nil, err
		}
	}
	if cursor.Shard < 0 || cursor.Shard > len(q.backends) {
		return nil, errors.New("invalid terminal export shard")
	}
	if cursor.After != "" {
		key, err := hex.DecodeString(cursor.After)
		if err != nil || !bytes.HasPrefix(key, []byte("lifecycle/terminal/")) || len(key) != len("lifecycle/terminal/")+32 {
			return nil, errors.New("invalid terminal export cursor")
		}
	}
	base, err := q.OpenWorkExport(ctx, WorkExportCursor{})
	if err != nil {
		return nil, err
	}
	for _, shard := range base.shards {
		for _, key := range [][]byte{lifecycleReconcileKey, lifecycleActivityCursorKey} {
			if _, c, e := shard.view.reader.Get(key); e == nil {
				c.Close()
				base.Close()
				return nil, errors.New("complete lifecycle reconciliation before terminal export")
			} else if !errors.Is(e, pebble.ErrNotFound) {
				base.Close()
				return nil, e
			}
		}
	}
	return &lifecycleExport{base: base, cursor: cursor}, nil
}
func (r *lifecycleExport) Close() error { return r.base.Close() }
func (r *lifecycleExport) NextPage(ctx context.Context, limit int) (page frontier.NativeTerminalRestorePage, err error) {
	if limit < 1 || limit > 128 {
		return page, errors.New("terminal export page limit must be 1–128")
	}
	if err = r.base.valid(ctx); err != nil {
		return page, err
	}
	prefix := []byte("lifecycle/terminal/")
	size := 0
	for r.cursor.Shard < len(r.base.shards) && page.Scanned < limit {
		shard := r.base.shards[r.cursor.Shard]
		it, e := shard.view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: []byte("lifecycle/terminal0")})
		if e != nil {
			return page, e
		}
		if r.cursor.After == "" {
			it.First()
		} else {
			key, _ := hex.DecodeString(r.cursor.After)
			it.SeekGE(key)
			if it.Valid() && bytes.Equal(it.Key(), key) {
				it.Next()
			}
		}
		stopped := false
		for it.Valid() && page.Scanned < limit {
			if e = ctx.Err(); e != nil {
				it.Close()
				return page, e
			}
			raw := it.Value()
			if len(raw) > maximumPageEventBytes {
				it.Close()
				return page, errors.New("terminal export record exceeds metadata bound")
			}
			if page.Scanned > 0 && size+len(raw) > maximumPageEventBytes {
				stopped = true
				break
			}
			size += len(raw)
			var state terminalWorkState
			if e = json.Unmarshal(raw, &state); e != nil {
				it.Close()
				return page, e
			}
			if state.Version != 1 || !bytes.Equal(it.Key(), lifecycleRecordKey(state.Work.URL)) {
				it.Close()
				return page, errors.New("terminal export identity mismatch")
			}
			r.cursor.After = hex.EncodeToString(it.Key())
			page.Scanned++
			blocked := func(uri string) bool { return pageBlockedURL(r.base.policy, uri) }
			cleaned, drop, _, e := cleanStoredRequest(StoredRequest{Work: state.Work}, blocked)
			if e != nil {
				it.Close()
				return page, e
			}
			if drop {
				page.Blocked++
				it.Next()
				continue
			}
			work := cleaned.Work
			parsed, e := url.Parse(work.URL)
			if e != nil || parsed.User != nil || parsed.Hostname() == "" {
				it.Close()
				return page, errors.New("invalid terminal export URL")
			}
			var metadata readyRequestMetadata
			if work.Extra != "" {
				if e = json.Unmarshal([]byte(work.Extra), &metadata); e != nil {
					it.Close()
					return page, e
				}
			}
			origins, overflow := mergeFutureOrigins(state.ImportedOrigins, metadata.SourceOrigins)
			request := message.FetcherRequest{URI: work.URL, Host: parsed.Hostname(), Protocol: types.ProtocolHTTP, Origin: work.Source, ScopeRoot: work.Scope, Depth: work.Depth, Hops: work.Hops, RequestID: types.UUID(work.RequestID), QueuedAt: work.QueuedAt, Attempt: metadata.Attempt, FrontierGeneration: metadata.Generation}
			active, e := preparedLifecycleActivity(shard.view, work.URL)
			if e != nil {
				it.Close()
				return page, e
			}
			anchor := state.RetentionFrom
			if anchor == 0 {
				anchor = state.CompletedAt
			}
			due := state.RevisitAt
			if due == 0 {
				due = state.ImportedRevisitDue
			}
			normal := overflow || !work.Repeated && !work.RepeatedExempt
			page.Rows = append(page.Rows, frontier.NativeTerminalRestore{Request: request, RetentionFrom: anchor, FutureDue: due, FutureOnly: state.FutureOnly, Active: active, Failed: state.Failed, Excluded: state.Excluded, DetailsExpired: state.DetailsExpired, DedupExpired: state.DedupExpired, Origins: origins, NormalPinned: normal, Repeated: work.Repeated && !normal})
			it.Next()
		}
		valid := it.Valid()
		e = it.Error()
		it.Close()
		if e != nil {
			return page, e
		}
		if !valid {
			r.cursor.Shard++
			r.cursor.After = ""
		} else if stopped || page.Scanned >= limit {
			break
		}
	}
	if err = r.base.valid(ctx); err != nil {
		return page, err
	}
	encoded, e := json.Marshal(r.cursor)
	if e != nil {
		return page, e
	}
	page.Cursor = string(encoded)
	page.Done = r.cursor.Shard == len(r.base.shards)
	return page, nil
}
