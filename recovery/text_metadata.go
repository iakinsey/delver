package recovery

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/resource/badgerstore"
	"net/url"
	"os"
	"strings"
	"sync/atomic"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
)

// Metadata copies may contain bounded hashed text sketches. Plaintext body
// fields, full n-gram outputs and unfamiliar relational schemas are rejected.
func inspectTextMetadata(raw []byte, extra []string) error {
	var value interface{}
	if e := content.Decode(raw, &value); e != nil {
		return e
	}
	fields := map[string]bool{}
	for _, name := range append([]string{"text", "ngram", "ngrams", "body", "raw_text", "raw_html", "html", "excerpt", "excerpts", "snippet", "snippets", "description"}, extra...) {
		fields[name] = true
	}
	var walk func(interface{}, string) error
	walk = func(value interface{}, parent string) error {
		switch node := value.(type) {
		case map[string]interface{}:
			for name, child := range node {
				if parent == "features" && fields[name] {
					return fmt.Errorf("body output field in metadata copy")
				}
				if fields[name] && child != nil {
					if retainedFetchMetric(parent, name, child) {
						continue
					}
					// Only the typed profile sketch is permitted to use this field name.
					if name == "text" && parent != "features" {
						encoded, e := json.Marshal(child)
						if e != nil {
							return e
						}
						var vector trap.HashVector
						if e = json.Unmarshal(encoded, &vector); e == nil && len(vector) <= 128 {
							continue
						}
					}
					return fmt.Errorf("plaintext output or unsupported text field in metadata copy")
				}
				if e := walk(child, name); e != nil {
					return e
				}
			}
		case []interface{}:
			for _, child := range node {
				if e := walk(child, parent); e != nil {
					return e
				}
			}
		}
		return nil
	}
	return walk(value, "")
}

// Fetch checkpoints use these names for numeric measurements, never page
// outputs. Accept only their exact shapes; unfamiliar fields remain errors.
func retainedFetchMetric(parent, name string, value interface{}) bool {
	number := func(value interface{}, integral bool) bool {
		n, ok := value.(json.Number)
		if !ok {
			return false
		}
		if integral {
			v, e := n.Int64()
			return e == nil && v >= 0
		}
		v, e := n.Float64()
		return e == nil && v >= 0
	}
	if name == "html" && (parent == "totals" || parent == "rates") {
		return number(value, parent == "totals")
	}
	if name != "body" || parent != "latencies" {
		return false
	}
	histogram, ok := value.(map[string]interface{})
	if !ok || len(histogram) != 5 {
		return false
	}
	for _, key := range []string{"count", "mean_ms", "p50_ms", "p95_ms", "max_ms"} {
		if !number(histogram[key], key == "count") {
			return false
		}
	}
	return true
}
func inspectTextSQLite(ctx context.Context, path string, fields []string) error {
	u := url.URL{Scheme: "file", Path: path}
	db, e := sql.Open("sqlite3", u.String()+"?mode=ro&_query_only=on&_busy_timeout=5000")
	if e != nil {
		return e
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, e := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if e != nil {
		return e
	}
	tables := []string{}
	for rows.Next() {
		var name string
		if e = rows.Scan(&name); e != nil {
			rows.Close()
			return e
		}
		tables = append(tables, name)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	known := map[string]bool{}
	for _, name := range []string{"meta", "progress", "hosts", "urls", "edges", "site_hosts", "records_schema", "saved_records", "repeated_meta", "repeated_families", "repeated_sites", "family_nodes", "members", "edge_multiplicity", "nodes", "tiles", "protection_analysis_jobs", "protection_analysis_receipts", "content_retention_jobs", "content_retention_sources", "content_retention_receipts", "decisions", "metadata", "entries", "sqlite_sequence", "sqlite_stat1", "sqlite_stat4"} {
		known[name] = true
	}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	for _, table := range tables {
		if !known[table] && !strings.HasPrefix(table, "records_text") && !strings.HasPrefix(table, "spatial") && !strings.HasPrefix(table, "edge_spatial") {
			return fmt.Errorf("unsupported SQLite recovery table")
		}
		columns, e := db.QueryContext(ctx, "PRAGMA table_info("+quote(table)+")")
		if e != nil {
			return e
		}
		names := []string{}
		for columns.Next() {
			var id, notNull, key int
			var name, kind string
			var defaultValue interface{}
			if e = columns.Scan(&id, &name, &kind, &notNull, &defaultValue, &key); e != nil {
				columns.Close()
				return e
			}
			names = append(names, name)
		}
		e = columns.Err()
		columns.Close()
		if e != nil {
			return e
		}
		allowedColumns := map[string]string{
			"meta":     "id known visited revision partial backfilled host_count edge_count value",
			"progress": "key value", "hosts": "id name known visited", "urls": "key host responded", "edges": "source target", "site_hosts": "host site",
			"records_schema": "version", "saved_records": "id key host uri ts status outcome payload",
			"repeated_meta": "id revision epoch", "repeated_families": "id epoch confirmed exempt representative payload", "repeated_sites": "site family epoch uri payload",
			"family_nodes": "node family internal", "members": "id node name known visited incoming outgoing", "edge_multiplicity": "source target links",
			"nodes": "id name known visited rank community x y incoming outgoing bridges", "tiles": "z x y png",
			"metadata": "kind id value", "entries": "owner id ordinal domain value",
			"protection_analysis_jobs": "id progress candidates", "protection_analysis_receipts": "job id location assessment disposition applied",
			"content_retention_jobs": "id progress", "content_retention_sources": "job source payload", "content_retention_receipts": "job source position uri effective_uri proof",
		}
		for _, name := range names {
			if columns, ok := allowedColumns[table]; ok && !strings.Contains(" "+columns+" ", " "+name+" ") {
				return fmt.Errorf("unsupported SQLite metadata column")
			}

			if name == "text" || name == "body" || name == "ngram" || name == "ngrams" || name == "excerpt" {
				return fmt.Errorf("unsupported plaintext SQLite column")
			}
			if name != "payload" && name != "progress" && name != "proof" && name != "assessment" && name != "candidates" && !(table == "progress" && name == "value") && !((table == "meta" || table == "metadata") && name == "value") {
				continue
			}
			values, e := db.QueryContext(ctx, "SELECT "+quote(name)+" FROM "+quote(table))
			if e != nil {
				return e
			}
			for values.Next() {
				var raw []byte
				if e = values.Scan(&raw); e != nil {
					values.Close()
					return e
				}
				trimmed := bytes.TrimSpace(raw)
				if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
					if e = inspectTextMetadata(trimmed, fields); e != nil {
						values.Close()
						return e
					}
				} else if name != "value" {
					values.Close()
					return fmt.Errorf("unsupported non-JSON metadata payload")
				}
			}
			e = values.Err()
			values.Close()
			if e != nil {
				return e
			}
		}
	}
	if len(tables) == 0 {
		return fmt.Errorf("empty or unrecognized SQLite copy")
	}
	return nil
}

// Badger v3 logs value-read failures and returns nil to its caller. A non-nil
// private logger prevents its nil-logger panic and makes these failures fatal to
// verification without retaining URLs or values from diagnostic messages.
type textAuditLogger struct{ failures atomic.Int64 }

func (l *textAuditLogger) Errorf(string, ...interface{}) { l.failures.Add(1) }
func (*textAuditLogger) Warningf(string, ...interface{}) {}
func (*textAuditLogger) Infof(string, ...interface{})    {}
func (*textAuditLogger) Debugf(string, ...interface{})   {}
func (l *textAuditLogger) check() error {
	if l.failures.Load() != 0 {
		return fmt.Errorf("frontier value-read failure prevents copy verification")
	}
	return nil
}

func inspectTextFrontier(ctx context.Context, path string, fields []string) (obsolete bool, err error) {
	log := &textAuditLogger{}
	db, e := badger.Open(badger.DefaultOptions(path).WithLogger(log).WithReadOnly(true).WithBlockCacheSize(16 << 20).WithIndexCacheSize(16 << 20))
	if e != nil {
		return false, e
	}
	defer func() {
		if e := db.Close(); err == nil {
			err = e
		}
	}()
	if e = frontier.InspectMetadata(ctx, db, func(raw []byte) error { return inspectTextMetadata(raw, fields) }); e != nil {
		return false, e
	}
	// Inspect only keys/versions here: old value pointers may legitimately refer
	// to GC'd logs. Their presence requires gated compaction, never silent success.
	e = db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.AllVersions = true
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		previous := ""
		for it.Rewind(); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			key := string(item.Key())
			if key == previous || item.IsDeletedOrExpired() {
				obsolete = true
				break
			}
			previous = key
		}
		return nil
	})
	if e != nil {
		return false, e
	}
	return obsolete, log.check()
}

// Called only on a private replacement tree after the complete deletion gate.
// The shared compact-copy primitive verifies every logical key/value/TTL before
// the original archive or directory can be atomically replaced.
func compactTextFrontier(ctx context.Context, path string) (err error) {
	log := &textAuditLogger{}
	db, e := badger.Open(badger.DefaultOptions(path).WithLogger(log).WithReadOnly(true).WithBlockCacheSize(16 << 20).WithIndexCacheSize(16 << 20))
	if e != nil {
		return e
	}
	target := path + ".text-compact"
	defer os.RemoveAll(target)
	_, _, e = badgerstore.CompactCopy(ctx, db, target)
	closeErr := db.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if e = log.check(); e != nil {
		return e
	}
	if e = os.RemoveAll(path); e != nil {
		return e
	}
	return os.Rename(target, path)
}
