package originfrontier

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

// Prefix positions are persisted in administrative cursors. Append new
// namespaces rather than changing their order.
var legacyEvidenceExportPrefixes = []string{"native/family-directory/", "repeated/site/", "repeated/member/", "trap/allow/", "trap/blocked/", "trap/gateway/", "trap/gateway-member/", message.AnalysisCompletionPrefix,
	"trap/pattern/", "trap/pattern-hold/", "trap/survey/", "trap/survey-delivery/", "trap/survey-hold/", "native/trap-owner-receipt/pattern/"}

type evidenceExportCursor struct {
	Shard, Prefix int
	After         string
}
type evidenceExport struct {
	base   *WorkExport
	cursor evidenceExportCursor
	match  func(string) bool
}

// OpenEvidenceRestoreSnapshot pins the same paused shard generations as work
// export. It translates the retained detector state, never raw response data or
// the private native physical layout. Reopen with Cursor after an interrupted
// destination commit; the caller must keep the source paused across reopenings.
func (q *PagedQueue) OpenEvidenceRestoreSnapshot(ctx context.Context, after string) (frontier.NativeEvidenceRestoreReader, error) {
	c := evidenceExportCursor{}
	if after != "" {
		if e := json.Unmarshal([]byte(after), &c); e != nil {
			return nil, e
		}
	}
	if c.Shard < 0 || c.Shard > len(q.backends) || c.Prefix < 0 || c.Prefix >= len(legacyEvidenceExportPrefixes) {
		return nil, errors.New("invalid evidence export cursor")
	}
	if c.After != "" {
		key, e := hex.DecodeString(c.After)
		if e != nil || len(key) > 4096 || !strings.HasPrefix(string(key), legacyEvidenceExportPrefixes[c.Prefix]) {
			return nil, errors.New("invalid evidence export seek")
		}
	}
	base, e := q.OpenWorkExport(ctx, WorkExportCursor{})
	if e != nil {
		return nil, e
	}
	p := q.options.Policy.RecoveryPolicy()
	m := protection.NewMatcher(p.Entries, p.Targets)
	return &evidenceExport{base: base, cursor: c, match: func(s string) bool { return m.Matches(s) || m.MatchesDomain(s) }}, nil
}
func (r *evidenceExport) Close() error { return r.base.Close() }
func (r *evidenceExport) NextPage(ctx context.Context, limit int) (out frontier.NativeEvidenceRestorePage, err error) {
	if limit < 1 || limit > 128 {
		return out, errors.New("evidence export batch must contain 1–128 records")
	}
	if err = r.base.valid(ctx); err != nil {
		return out, err
	}
	next := r.cursor
	size := 0
	for next.Shard < len(r.base.shards) && out.Scanned < limit {
		shard := r.base.shards[next.Shard]
		reader := spineEvidenceReader{store: shard.store, view: shard.view}
		var after []byte
		if next.After != "" {
			after, _ = hex.DecodeString(next.After)
		}
		rows, e := reader.Scan(ctx, []byte(legacyEvidenceExportPrefixes[next.Prefix]), after, 1)
		if e != nil {
			return out, e
		}
		if len(rows) == 0 {
			next.Prefix++
			next.After = ""
			if next.Prefix == len(legacyEvidenceExportPrefixes) {
				next.Shard++
				next.Prefix = 0
			}
			continue
		}
		row := rows[0]
		var record frontier.ReplayDetectorRecord
		switch next.Prefix {
		case 0:
			record, e = codec.LegacyFamilyRecord(ctx, reader, row)
		case 1:
			record, e = codec.LegacyRepeatedSiteRecord(row)
		case 2:
			// Legacy membership values are observation counts, not source IDs.
			// The classifier tests existence; retained site windows supply counts.
			var epoch string
			if e = json.Unmarshal(row.Value, &epoch); e == nil {
				parts := strings.Split(strings.TrimPrefix(string(row.Key), "repeated/member/"), "/")
				if len(parts) != 2 {
					return out, errors.New("invalid family membership key")
				}
				family, load := codec.ReadRepeatedOwnerState(ctx, reader, parts[0])
				e = load
				if e == nil && family.Epoch == epoch {
					record = frontier.ReplayDetectorRecord{Key: string(row.Key), Value: json.RawMessage("1")}
				}
			}
		default:
			record = frontier.ReplayDetectorRecord{Key: string(row.Key), Value: row.Value}
		}
		if e != nil {
			return out, e
		}
		if record.Key != "" {
			if e = frontier.ValidateReplayDetectorRecord(record.Key, record.Value); e != nil {
				return out, e
			}
			for _, part := range strings.Split(record.Key, "/") {
				if r.match(site.HTTPURL(part)) {
					return out, protection.ErrBlocked
				}
			}
			_, changed, e := protection.SanitizeJSON(record.Value, r.match)
			if e != nil {
				return out, e
			}
			if changed {
				return out, protection.ErrBlocked
			}
			if len(record.Value) > 128<<20 {
				return out, errors.New("detector export exceeds retained decode bound")
			}
			out.Rows = append(out.Rows, record)
			size += len(record.Value)
		}
		out.Scanned++
		next.After = hex.EncodeToString(row.Key)
		if size >= 4<<20 {
			break
		}
	}
	if e := r.base.valid(ctx); e != nil {
		return out, e
	}
	raw, e := json.Marshal(next)
	if e != nil {
		return out, e
	}
	r.cursor = next
	out.Cursor, out.Done = string(raw), next.Shard == len(r.base.shards)
	return out, nil
}
