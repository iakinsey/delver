package frontier

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/stretchr/testify/require"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Explicit stored-data gate: make test-repeated-history. Inputs contain compact
// fingerprints and graph metadata, never bodies; this test has no HTTP client.
func TestRepeatedStoredReplayFromProfiles(t *testing.T) {
	if os.Getenv("DELVER_REPEATED_STORED_REPLAY") != "1" {
		t.Skip("run make test-repeated-history with stored profile and graph inputs")
	}
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	file, err := os.Open(os.Getenv("DELVER_REPEATED_PROFILES"))
	require.NoError(t, err)
	defer file.Close()
	gz, err := gzip.NewReader(file)
	require.NoError(t, err)
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	scanner.Buffer(make([]byte, 64<<10), 256<<10)
	type row struct {
		Profile repetition.Profile `json:"profile"`
		Reason  string             `json:"reason"`
	}
	targetRaw, err := os.ReadFile(os.Getenv("DELVER_REPEATED_TARGETS"))
	require.NoError(t, err)
	targets := map[string]bool{}
	for _, name := range strings.Fields(string(targetRaw)) {
		targets[name] = true
	}
	require.GreaterOrEqual(t, len(targets), 3)
	own := map[string]int{}
	forwarded := map[string]int{}
	counts := map[string]int64{}
	processed := 0
	ledgerPath := filepath.Join(t.TempDir(), "report.sqlite")
	ledger, err := report.Open(ledgerPath, false)
	require.NoError(t, err)
	defer ledger.Close()
	batch := []row{}
	// Exercise the same bounded transaction path as stored-results analysis.
	commit := func(values []row) error {
		prepared := make([]RepeatedAnalysis, 0, len(values))
		for _, r := range values {
			uris := []string{r.Profile.URI}
			if r.Profile.RequestedURI != "" {
				uris = append(uris, r.Profile.RequestedURI)
			}
			prepared = append(prepared, RepeatedAnalysis{s, r.Profile, r.Reason, uris})
		}
		return s.AnalyzeRepeatedBatch(ctx, prepared, 1)
	}
	flush := func() {
		require.NoError(t, commit(batch))
		require.NoError(t, s.FlushRepeated(ctx, ledger))
		batch = batch[:0]
	}
	for scanner.Scan() {
		var r row
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &r))
		processed++
		counts[r.Reason]++
		parsed, err := url.Parse(r.Profile.URI)
		require.NoError(t, err)
		if r.Reason == "" && targets[parsed.Hostname()] {
			own[parsed.Hostname()]++
		}
		if r.Profile.RequestedURI != "" {
			p, err := url.Parse(r.Profile.RequestedURI)
			require.NoError(t, err)
			if targets[p.Hostname()] {
				forwarded[p.Hostname()]++
			}
		}
		batch = append(batch, r)
		if len(batch) == 128 {
			flush()
		}
		if processed%20000 == 0 {
			t.Log("replayed", processed)
		}
	}
	require.NoError(t, scanner.Err())
	if len(batch) > 0 {
		flush()
	}
	require.Positive(t, processed)
	require.NoError(t, s.FlushRepeated(ctx, ledger))
	raw, err := os.ReadFile(os.Getenv("DELVER_REPEATED_GRAPH"))
	require.NoError(t, err)
	var tables map[string][][]interface{}
	require.NoError(t, json.Unmarshal(raw, &tables))
	db, err := sql.Open("sqlite3", ledgerPath)
	require.NoError(t, err)
	defer db.Close()
	tx, err := db.Begin()
	require.NoError(t, err)
	for _, table := range []string{"meta", "hosts", "edges"} {
		_, err = tx.Exec("DELETE FROM " + table)
		require.NoError(t, err)
		rows := tables[table]
		if len(rows) == 0 {
			continue
		}
		stmt, err := tx.Prepare("INSERT INTO " + table + " VALUES(" + strings.TrimSuffix(strings.Repeat("?,", len(rows[0])), ",") + ")")
		require.NoError(t, err)
		for _, values := range rows {
			_, err = stmt.Exec(values...)
			require.NoError(t, err)
		}
		require.NoError(t, stmt.Close())
	}
	require.NoError(t, tx.Commit())
	options := report.DefaultAtlasOptions()
	rawPath := filepath.Join(t.TempDir(), "raw.sqlite")
	unfolded, err := ledger.GenerateAtlas(ctx, rawPath, "stored-raw", options, func(string) {})
	require.NoError(t, err)
	options.FoldRepeatedPages = true
	foldPath := filepath.Join(t.TempDir(), "folded.sqlite")
	folded, err := ledger.GenerateAtlas(ctx, foldPath, "stored-folded", options, func(string) {})
	require.NoError(t, err)
	require.Less(t, folded.Hosts, unfolded.Hosts)
	foldedDB, err := sql.Open("sqlite3", "file:"+foldPath+"?mode=ro")
	require.NoError(t, err)
	defer foldedDB.Close()
	rows, err := foldedDB.Query("SELECT m.name,f.family FROM members m JOIN family_nodes f ON f.node=m.node ORDER BY m.name")
	require.NoError(t, err)
	members := map[string]string{}
	familyMembers := map[string]int{}
	for rows.Next() {
		var name, family string
		require.NoError(t, rows.Scan(&name, &family))
		if targets[name] {
			require.Positive(t, own[name], "a redirected response cannot invent first-party content for %s", name)
			members[name] = family
			familyMembers[family]++
		}
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.GreaterOrEqual(t, len(members), 3, "the recorded target cohort must actually fold")
	largest := 0
	for _, n := range familyMembers {
		if n > largest {
			largest = n
		}
	}
	require.GreaterOrEqual(t, largest, 3)
	for name := range members {
		found, err := report.AtlasSearch(ctx, foldPath, name, folded.ID)
		require.NoError(t, err)
		require.Len(t, found, 1)
		require.NotEqual(t, name, found[0].Name)
		require.True(t, strings.HasPrefix(found[0].Name, "Family "))
	}
	// Folding never changes the raw graph or its incoming-link propagation.
	rawDB, err := sql.Open("sqlite3", "file:"+rawPath+"?mode=ro")
	require.NoError(t, err)
	defer rawDB.Close()
	var rawMembers int
	for name := range members {
		var n int
		require.NoError(t, rawDB.QueryRow("SELECT count(*) FROM nodes WHERE name=?", name).Scan(&n))
		require.Equal(t, 1, n)
		rawMembers += n
	}
	evidence := map[string]interface{}{"profiles": processed, "coverage": counts, "target_hosts": len(targets), "target_hosts_with_own_content": len(own), "target_hosts_folded": len(members), "target_families": familyMembers, "largest_target_family": largest, "members": members, "raw_members_retained": rawMembers, "raw_hosts": unfolded.Hosts, "folded_hosts": folded.Hosts, "raw_edges": unfolded.Edges, "folded_edges": folded.Edges, "redirected_target_sources": len(forwarded), "profile_version": repetition.ProfileVersion}
	t.Log(fmt.Sprint("stored family folding: ", len(members), " targets, ", len(familyMembers), " families"))
	if output := os.Getenv("DELVER_VALIDATION_ROOT"); output != "" {
		require.NoError(t, os.MkdirAll(output, 0700))
		data, err := json.MarshalIndent(evidence, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(output, "stored-folding.json"), data, 0600))
	}
}
