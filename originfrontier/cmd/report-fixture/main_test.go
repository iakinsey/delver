package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func sourceFixture(t *testing.T) (*protection.Policy, string) {
	t.Helper()
	root := t.TempDir()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	path := filepath.Join(root, "report.sqlite")
	s, err := report.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	s.SetProtection(p)
	defer s.Close()
	ctx := context.Background()
	links := []report.URL{{URI: "https://allow.test/a", Origin: "https://source.test/"}, {URI: "https://deny.test/a", Origin: "https://source.test/"}}
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://allow.test/a", RequestID: "fixture"}, Success: true, HTTPCode: 200, Timestamp: 1}, Features: map[string]interface{}{"title": "Original title must not be copied", "text": "Page body must never enter the metadata cohort"}}
	if err = s.RecordDiscovery(ctx, "delivery", c, links); err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		if err = s.Response(ctx, link.URI, 200); err != nil {
			t.Fatal(err)
		}
	}
	state := p.Snapshot()
	list := protection.List{ID: "deny", Name: "Deny", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "deny.test", Domain: true}}}
	if err = p.Update(state.Revision, []protection.List{list}, state.Rules); err != nil {
		t.Fatal(err)
	}
	return p, path
}
func unpack(t *testing.T, data []byte) []byte {
	t.Helper()
	z, e := gzip.NewReader(bytes.NewReader(data))
	if e != nil {
		t.Fatal(e)
	}
	defer z.Close()
	raw, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	return raw
}

func TestMetadataCohortUsesSnapshotProtectionAndRestoresExactSelectedRows(t *testing.T) {
	ctx := context.Background()
	p, path := sourceFixture(t)
	var data bytes.Buffer
	h := sha256.Sum256([]byte("https://allow.test/a"))
	hot := map[string]bool{string(h[:]): false}
	if err := captureCohort(ctx, path, p, 8, 128, 100, hot, &data); err != nil {
		t.Fatal(err)
	}
	raw := unpack(t, data.Bytes())
	for _, bad := range [][]byte{[]byte("deny.test"), []byte("Original title must not be copied"), []byte("Page body must never")} {
		if bytes.Contains(raw, bad) {
			t.Fatal("unprotected/plaintext data entered cohort")
		}
	}
	var again bytes.Buffer
	if err := captureCohort(ctx, path, p, 8, 128, 100, hot, &again); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data.Bytes(), again.Bytes()) {
		t.Fatal("unchanged source produced nondeterministic cohort")
	}
	output := filepath.Join(t.TempDir(), "restored.sqlite")
	if err := restore(ctx, output, p, bytes.NewReader(data.Bytes())); err != nil {
		t.Fatal(err)
	}
	s, err := report.Open(output, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 || counts.Edges != 1 {
		t.Fatal(counts, err)
	}
	db, err := dbOpen(output, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow("SELECT COUNT(*) FROM saved_records").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	original, err := report.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	counts, err = original.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal("capture mutated source", counts, err)
	}
}

func TestMetadataCohortRejectsCorruptionAndIncompleteInput(t *testing.T) {
	ctx := context.Background()
	p, path := sourceFixture(t)
	var data bytes.Buffer
	if err := captureCohort(ctx, path, p, 8, 128, 100, nil, &data); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{data.Bytes()[:data.Len()/2], []byte("not gzip")} {
		if err := restore(ctx, filepath.Join(t.TempDir(), "broken.sqlite"), p, bytes.NewReader(bad)); err == nil {
			t.Fatal("accepted incomplete cohort")
		}
	}
	raw := unpack(t, data.Bytes())
	lines := bytes.Split(bytes.TrimSpace(raw), []byte{'\n'})
	var footer row
	if err := json.Unmarshal(lines[len(lines)-1], &footer); err != nil {
		t.Fatal(err)
	}
	footer.Digest = hex.EncodeToString(make([]byte, 32))
	lines[len(lines)-1], _ = json.Marshal(footer)
	var changed bytes.Buffer
	z := gzip.NewWriter(&changed)
	z.Write(bytes.Join(lines, []byte{'\n'}))
	z.Write([]byte{'\n'})
	z.Close()
	if err := restore(ctx, filepath.Join(t.TempDir(), "wrong.sqlite"), p, bytes.NewReader(changed.Bytes())); err == nil {
		t.Fatal("accepted wrong logical digest")
	}
}

func TestMetadataCohortIncludesHotKeysOutsideStratifiedSample(t *testing.T) {
	ctx := context.Background()
	p, path := sourceFixture(t)
	db, err := dbOpen(path, false)
	if err != nil {
		t.Fatal(err)
	}
	var host int64
	if err = db.QueryRow("SELECT id FROM hosts WHERE name='allow.test'").Scan(&host); err != nil {
		t.Fatal(err)
	}
	// With a single prefix and limit 1 only the smallest URL hash is sampled.
	var high []byte
	for n := 0; n < 32; n++ {
		key := sha256.Sum256([]byte{byte(n)})
		if _, err = db.Exec("INSERT OR IGNORE INTO urls(key,host) VALUES(?,?)", key[:], host); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.QueryRow("SELECT key FROM urls WHERE host=? ORDER BY key DESC LIMIT 1", host).Scan(&high); err != nil {
		t.Fatal(err)
	}
	db.Close()
	var data bytes.Buffer
	if err = captureCohort(ctx, path, p, 1, 1, 0, map[string]bool{string(high): false}, &data); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "hot.sqlite")
	if err = restore(ctx, output, p, bytes.NewReader(data.Bytes())); err != nil {
		t.Fatal(err)
	}
	db, err = dbOpen(output, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow("SELECT COUNT(*) FROM urls WHERE key=?", high).Scan(&n); err != nil || n != 1 {
		t.Fatal("hot URL was not retained", n, err)
	}
}

func TestHotOwnershipRequiresVerifiedCompleteRecordInput(t *testing.T) {
	ctx := context.Background()
	p, _ := sourceFixture(t)
	root := t.TempDir()
	owners := filepath.Join(root, "owners.jsonl")
	records := filepath.Join(root, "records.jsonl")
	ownerData := []byte("{\"Row\":{\"id\":1}}\n{\"Row\":{\"id\":2}}\n")
	recordData := []byte("{\"id\":1,\"uri\":\"https://allow.test/a\"}\n{\"id\":2,\"uri\":\"https://deny.test/a\"}\n")
	if err := os.WriteFile(owners, ownerData, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(records, recordData, 0600); err != nil {
		t.Fatal(err)
	}
	digest := func(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
	hot, err := readHotKeys(ctx, p, owners, digest(ownerData), records, digest(recordData))
	if err != nil || len(hot) != 1 {
		t.Fatal(len(hot), err)
	}
	if _, err = readHotKeys(ctx, p, owners, strings.Repeat("0", 64), records, digest(recordData)); err == nil {
		t.Fatal("unverified ownership accepted")
	}
	incomplete := []byte("{\"id\":1,\"uri\":\"https://allow.test/a\"}\n")
	os.WriteFile(records, incomplete, 0600)
	if _, err = readHotKeys(ctx, p, owners, digest(ownerData), records, digest(incomplete)); err == nil {
		t.Fatal("incomplete hot records accepted")
	}
}

func TestHotOwnershipWithLocationsDoesNotRereadHistoricalRecords(t *testing.T) {
	ctx := context.Background()
	p, _ := sourceFixture(t)
	path := filepath.Join(t.TempDir(), "owners.jsonl")
	data := []byte("{\"Row\":{\"id\":1,\"uri\":\"https://allow.test/a\"}}\n")
	os.WriteFile(path, data, 0600)
	h := sha256.Sum256(data)
	keys, err := readHotKeys(ctx, p, path, hex.EncodeToString(h[:]), "/missing/historical-records", "")
	if err != nil || len(keys) != 1 {
		t.Fatal(len(keys), err)
	}
}

func TestCredentialQueriesAreNotExportedAsMetadataLocations(t *testing.T) {
	for _, value := range []string{"https://site.test/a?api_key=secret", "https://site.test/?X-Amz-Signature=secret", "https://user:pass@site.test/"} {
		if !sensitiveURL(value) {
			t.Fatal("credential query not recognized")
		}
	}
	if sensitiveURL("https://site.test/page?id=3&q=example") {
		t.Fatal("ordinary location rejected")
	}
}
