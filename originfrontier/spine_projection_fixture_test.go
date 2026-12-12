package originfrontier_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

// Snapshot-derived report metadata only. This does not fabricate an observation
// chronology or load captured pages, text, n-grams or fingerprint internals.
func capturedProjectionFamilies(b *testing.B, policy *protection.Policy) ([]repetition.Update, string) {
	b.Helper()
	path := os.Getenv("DELVER_SPINE_FAMILY_PROJECTIONS")
	if path == "" {
		if os.Getenv("DELVER_SPINE_FAMILIES_SEPARATE") == "true" {
			b.Fatal("separate family comparison requires captured projections")
		}
		return nil, ""
	}
	raw, e := os.ReadFile(path)
	if e != nil {
		b.Fatal(e)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if digest != os.Getenv("DELVER_SPINE_FAMILY_PROJECTIONS_SHA256") {
		b.Fatal("captured family projection hash mismatch")
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	var rows []repetition.Update
	for scanner.Scan() {
		var entry struct {
			Value repetition.Update `json:"value"`
		}
		if e = json.Unmarshal(scanner.Bytes(), &entry); e != nil {
			b.Fatal(e)
		}
		rows = append(rows, entry.Value)
	}
	if e = scanner.Err(); e != nil {
		b.Fatal(e)
	}

	var families []repetition.Family
	var hosts []repetition.Host
	for _, row := range rows {
		for _, family := range row.Families {
			if family.Representative == "" || family.Sites == 0 {
				b.Fatal("non-deletion family fixture required")
			}
			if e = policy.Check(family.Representative); e != nil {
				b.Fatal("captured family is no longer permitted", e)
			}
			families = append(families, family)
		}
		if row.Host != nil {
			hosts = append(hosts, *row.Host)
		}
		hosts = append(hosts, row.Hosts...)
	}
	if len(families) < 4 || len(hosts) != len(families) {
		b.Fatal("equal bounded family and host projection cohorts required")
	}
	for _, host := range hosts {
		if e = policy.Check(host.URI); e != nil {
			b.Fatal("captured host is no longer permitted", e)
		}
	}
	sort.Slice(families, func(i, j int) bool { return families[i].ID < families[j].ID })
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].URI < hosts[j].URI })
	var out []repetition.Update
	for i, family := range families {
		// Adjacent rows share a transaction, not an invented membership. Preserve
		// confirmed/unconfirmed states and every host's recorded family or absence.
		out = append(out, repetition.Update{Epoch: family.Epoch, Families: []repetition.Family{family}, Hosts: []repetition.Host{hosts[i]}})
	}

	return out, digest
}

func projectionFamilyAt(families []repetition.Update, owner, cycle int) []repetition.Update {
	if len(families) == 0 {
		return nil
	}
	// Clone the compact metadata for caller ownership; keep the captured measured
	// similarities and membership, while making each cycle's counters distinct.
	raw, _ := json.Marshal(families[(owner+cycle)%len(families)])
	var u repetition.Update
	_ = json.Unmarshal(raw, &u)
	for i := range u.Families {
		u.Families[i].Observations += cycle + 1
	}
	return []repetition.Update{u}
}

func projectionFamilyHash(b *testing.B, path string) (string, int) {
	b.Helper()
	db, e := sql.Open("sqlite3", "file:"+path+"?mode=ro&_query_only=1")
	if e != nil {
		b.Fatal(e)
	}
	defer db.Close()
	rows, e := db.QueryContext(context.Background(), `SELECT 'family',id,payload FROM repeated_families UNION ALL SELECT 'host',site,payload FROM repeated_sites ORDER BY 1,2`)
	if e != nil {
		b.Fatal(e)
	}
	defer rows.Close()
	h := sha256.New()
	n := 0
	for rows.Next() {
		var kind, key string
		var raw []byte
		if e = rows.Scan(&kind, &key, &raw); e != nil {
			b.Fatal(e)
		}
		fmt.Fprintf(h, "%s:%s:%x\n", kind, key, raw)
		n++
	}
	if e = rows.Err(); e != nil {
		b.Fatal(e)
	}
	var revision int64
	var epoch string
	if e = db.QueryRowContext(context.Background(), `SELECT revision,epoch FROM repeated_meta WHERE id=1`).Scan(&revision, &epoch); e != nil {
		b.Fatal(e)
	}
	fmt.Fprintf(h, "meta:%d:%s\n", revision, epoch)
	return hex.EncodeToString(h.Sum(nil)), n
}

// The comparison keeps IDENTICAL durable source events on both sides. The
// baseline commits the existing family projection separately before metadata
// acknowledgment/retirement; the candidate commits both in one transaction.
func splitCapturedReportProjection(ctx context.Context, receiver *report.Store, sources []next.SpineReportSource, cycle int) (uint64, error) {
	batches := make([]report.SourceReportBatch, 0, len(sources))
	var families []repetition.Update
	after := int64(cycle * len(sources))
	for _, source := range sources {
		position, e := receiver.ReportSourceCheckpoint(ctx, source.Source)
		if e != nil {
			return 0, e
		}
		updates, through, e := source.Store.ReadReportSource(ctx, uint64(position), 128/len(sources))
		if e != nil {
			return 0, e
		}
		for i := range updates {
			for _, u := range updates[i].Repeated {
				u.Revision = after + int64(len(families)) + 1
				families = append(families, u)
			}
			updates[i].Repeated = nil
		}
		batches = append(batches, report.SourceReportBatch{Source: source.Source, After: position, Through: int64(through), Updates: updates})
	}
	if len(families) != len(sources) {
		return 0, fmt.Errorf("split comparison expected one family input per source: %d", len(families))
	}
	if _, e := receiver.ApplyRepeatedSource(ctx, "separate-family-projection", after, after+int64(len(families)), families); e != nil {
		return 0, e
	}
	applied, e := receiver.ApplyReportSources(ctx, batches)
	if e != nil {
		return 0, e
	}
	done := make(chan error, len(sources))
	for _, source := range sources {
		go func(source next.SpineReportSource) {
			_, _, e := source.Store.RetireReportEffects(ctx, uint64(applied[source.Source]))
			done <- e
		}(source)
	}
	for range sources {
		if e := <-done; e != nil {
			return 0, e
		}
	}
	return 0, nil
}
