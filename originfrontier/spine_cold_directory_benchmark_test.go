package originfrontier

// This offline screen measures the packed hash-partitioned receipt lookup.
// Runtime ownership, invalidation, purge and durable seals are tested separately
// in spine_cold_snapshot_test.go; these timings alone are not live acceptance.
import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// Full existing key, flags, existing ID, known/visited sequences and host
// fingerprint. URLs stay in the primary store; a caller supplies its URL and
// host and both identities are verified before reconstructing a prior receipt.

func coldDirectoryProcessIO(b *testing.B) map[string]uint64 {
	b.Helper()
	raw, err := os.ReadFile("/proc/self/io")
	if err != nil {
		b.Fatal("Linux process I/O counters required for the offline screen", err)
	}
	out := make(map[string]uint64)
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}
		n, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil {
			b.Fatal(err)
		}
		out[strings.TrimSuffix(parts[0], ":")] = n
	}
	return out
}

// Legacy receipts may retain a full URL hash and host without its plaintext
// URL. Domain/quarantine checks use the shared matcher; active URL-only entries
// can also be compared exactly in the same existing canonical hash namespace.
// This checks stored destination policy, never content rules or future fetches.
type coldDirectoryPolicy struct {
	policy  *protection.Policy
	urls    map[[32]byte]bool
	origins []coldDirectoryOrigin
}

type coldDirectoryOrigin struct {
	host string
	err  error
}

func newColdDirectoryPolicy(p *protection.Policy) (coldDirectoryPolicy, error) {
	c := coldDirectoryPolicy{policy: p, urls: make(map[[32]byte]bool), origins: make([]coldDirectoryOrigin, 4096)}
	for _, list := range p.Snapshot().Lists {
		if !list.Enabled || list.Updated.IsZero() {
			continue
		}
		for _, entry := range list.Entries {
			if entry.Domain {
				continue
			}
			uri, _, err := report.Normalize(entry.Value)
			if err != nil {
				return c, err
			}
			var key [32]byte
			copy(key[:], nativeURLKey(uri)[1:])
			c.urls[key] = true
		}
	}
	return c, nil
}

func (p coldDirectoryPolicy) check(row nativeURLReceipt, key []byte) error {
	if len(key) != 33 || key[0] != 'U' {
		return errors.New("invalid cold receipt key")
	}
	if row.URI != "" {
		if !bytes.Equal(nativeURLKey(row.URI), key) {
			return errors.New("cold receipt identity mismatch")
		}
		_, host, err := report.Normalize(row.URI)
		if err != nil || host != row.Host {
			return errors.New("cold receipt host mismatch")
		}
		return p.policy.Check(row.URI)
	}
	// The benchmark's copied policy is immutable for the entire build (checked
	// before publication). Bound repeated setup checks by exact hostname; this
	// cache is not enabled in the running crawler or in the timed comparisons.
	slot := &p.origins[URLFingerprint(row.Host)%uint64(len(p.origins))]
	if slot.host != row.Host || row.Host == "" {
		slot.host, slot.err = row.Host, p.policy.CheckOrigin(site.HTTPURL(row.Host))
	}
	if err := slot.err; err != nil {
		return err
	}
	var hash [32]byte
	copy(hash[:], key[1:])
	if p.urls[hash] {
		return protection.ErrBlocked
	}
	return nil
}

func TestColdDirectoryOpaqueKeysRespectDestinationPolicy(t *testing.T) {
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	lists := []protection.List{
		{ID: "active", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}, {Value: "http://url-only.test/"}, {Value: "https://page.test/restricted?x=1"}}},
		{ID: "disabled", Name: "Disabled", Enabled: false, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "http://disabled.test/"}}},
	}
	if err := p.Update(p.Configuration().Revision, lists, p.Configuration().Rules); err != nil {
		t.Fatal(err)
	}
	c, err := newColdDirectoryPolicy(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{"http://blocked.test/", "https://sub.blocked.test:8443/path", "http://url-only.test/", "https://page.test/restricted?x=1", "http://url-only.test/allowed", "https://page.test/other", "http://disabled.test/"} {
		normalized, host, err := report.Normalize(uri)
		if err != nil {
			t.Fatal(err)
		}
		row := nativeURLReceipt{Host: host}
		got, want := c.check(row, nativeURLKey(normalized)), p.Check(normalized)
		if !errors.Is(got, want) || (got == nil) != (want == nil) {
			t.Fatal("opaque destination check changed URL/domain scope", uri, got, want)
		}
	}
}

type coldDirectoryProbe struct {
	key     [32]byte
	row     nativeURLReceipt
	present bool
}

func sampleColdDirectoryProbe(probes []coldDirectoryProbe, p coldDirectoryProbe, eligible uint64, limit int) []coldDirectoryProbe {
	if len(probes) < limit {
		return append(probes, p)
	}
	if at := historyMix(eligible) % eligible; at < uint64(limit) {
		probes[at] = p
	}
	return probes
}

func TestColdDirectorySampleTracksEligibleRatherThanScannedRows(t *testing.T) {
	var probes []coldDirectoryProbe
	for eligible := uint64(1); eligible <= 10000; eligible++ {
		var p coldDirectoryProbe
		binary.BigEndian.PutUint64(p.key[:], eligible)
		probes = sampleColdDirectoryProbe(probes, p, eligible, 128)
	}
	if len(probes) != 128 {
		t.Fatal("bounded eligible sample was not filled", len(probes))
	}
	late := 0
	for _, p := range probes {
		if binary.BigEndian.Uint64(p.key[:]) > 5000 {
			late++
		}
	}
	if late < 40 || late > 90 {
		t.Fatal("sample omitted later eligible history", late)
	}
}

type coldScreenReader interface {
	receipt([]byte, string, string, []byte) (nativeURLReceipt, bool, error)
}

type coldScreenWriter interface {
	addReceipt([]byte, nativeURLReceipt) error
	finish() error
	stats() (uint64, uint64)
}

func TestColdDirectoryScreenFullKeysEmptyBucketsAndStates(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "cold-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := newColdDirectoryScreen(f, 10000)
	w := newColdDirectoryWriter(s)
	for i := uint64(0); i < 10000; i++ {
		var key [32]byte
		binary.BigEndian.PutUint64(key[:], i*1000000000000000)
		if err := w.add(key[:], i%2 == 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	scratch := make([]byte, 64<<10)
	for i := uint64(0); i < 10000; i++ {
		var key [32]byte
		binary.BigEndian.PutUint64(key[:], i*1000000000000000)
		found, visited, err := s.lookup(key[:], scratch)
		if err != nil || !found || visited != (i%2 == 0) {
			t.Fatal("membership changed", i, found, visited, err)
		}
		key[31] = 1 // same prefix and first 248 bits; full identity must match
		if found, _, err := s.lookup(key[:], scratch); err != nil || found {
			t.Fatal("unrelated full key matched", i, err)
		}
	}
}

func TestColdDirectoryReceiptRoundTripsMetadataAndChecksIdentity(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "cold-receipts-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := newColdDirectoryScreen(f, 2)
	w := newColdDirectoryWriter(s)
	rows := []struct {
		uri string
		row nativeURLReceipt
	}{
		{"http://full.test/page", nativeURLReceipt{ID: ^uint64(0), Host: "full.test", URI: "http://full.test/page", Responded: true, KnownAt: ^uint64(0) - 1, VisitedAt: 9007199254740993}},
		{"http://opaque.test/page", nativeURLReceipt{ID: 2, Host: "opaque.test", KnownAt: 19}},
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(nativeURLKey(rows[i].uri), nativeURLKey(rows[j].uri)) < 0 })
	for _, r := range rows {
		if err := w.addReceipt(nativeURLKey(r.uri)[1:], r.row); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	scratch := make([]byte, 64<<10)
	for _, r := range rows {
		got, found, err := s.receipt(nativeURLKey(r.uri)[1:], r.row.Host, r.uri, scratch)
		if err != nil || !found || got != r.row {
			t.Fatal("packed receipt changed metadata", got, found, err)
		}
		if _, _, err := s.receipt(nativeURLKey(r.uri)[1:], "wrong.test", r.uri, scratch); err == nil {
			t.Fatal("mismatched receipt hostname accepted")
		}
		if r.row.URI != "" {
			if _, _, err := s.receipt(nativeURLKey(r.uri)[1:], r.row.Host, "http://other.test/", scratch); err == nil {
				t.Fatal("mismatched receipt URL accepted")
			}
		}
	}
}

func BenchmarkNativeCapturedColdDirectory(b *testing.B) {
	layoutPath, policyPath, artifact := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY"), os.Getenv("DELVER_NATIVE_COLD_SCREEN")
	if layoutPath == "" || policyPath == "" || artifact == "" {
		b.Fatal("closed isolated layout, current protection policy and private DELVER_NATIVE_COLD_SCREEN directory required")
	}
	layout, err := ReadLayout(layoutPath)
	if err != nil || len(layout.Shards) == 0 {
		b.Fatal("isolated layout required", err)
	}
	if os.Getenv("DELVER_NATIVE_COLD_CACHE") != "" {
		for _, shard := range layout.Shards {
			resolved, err := filepath.EvalSymlinks(shard.Path)
			if err != nil || resolved != shard.Path || !isolatedCapturedShardPath(resolved) {
				b.Fatal("cold file advice is restricted to verified private experiment paths", err)
			}
		}
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	policyBefore, _ := json.Marshal(policy.Snapshot())
	capturedPolicy, err := newColdDirectoryPolicy(policy)
	if err != nil {
		b.Fatal(err)
	}
	// Screen the largest actual physical shard first. No synthetic-only state
	// substitutes for it; no runtime service or network listener is started.
	shard := layout.Shards[0]
	openReadOnly := func() (*pebble.DB, error) {
		return pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: int64(layout.CacheMiB/len(layout.Shards)) * 3 << 18})
	}
	db, err := openReadOnly()
	if err != nil {
		b.Fatal(err)
	}
	snapshot := db.NewSnapshot()
	setupClosed := false
	defer func() {
		if !setupClosed {
			snapshot.Close()
			db.Close()
		}
	}()
	raw, closer, err := snapshot.Get(nativeURLTotalsKey)
	if err != nil {
		b.Fatal(err)
	}
	counts, err := decodeNativeURLCounts(raw)
	closer.Close()
	if err != nil || counts.Known < 100000 {
		b.Fatal("insufficient actual capture", err)
	}
	type coldLevel struct {
		target    uint64
		file      *os.File
		directory int64
		reader    coldScreenReader
		writer    coldScreenWriter
	}
	levels := []coldLevel{{target: counts.Known}}
	if growth := os.Getenv("DELVER_NATIVE_COLD_GROWTH"); growth != "" {
		if growth != "1" || counts.Known < 2000000 {
			b.Fatal("growth screen requires DELVER_NATIVE_COLD_GROWTH=1 and at least two million captured records")
		}
		levels = []coldLevel{{target: 100000}, {target: 1000000}, {target: counts.Known}}
	}
	paged := os.Getenv("DELVER_NATIVE_COLD_PAGED")
	if paged != "" && paged != "1" {
		b.Fatal("DELVER_NATIVE_COLD_PAGED must be empty or 1")
	}
	for i := range levels {
		f, err := os.OpenFile(filepath.Join(artifact, fmt.Sprintf("cold-membership-%d.screen", levels[i].target)), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			b.Fatal(err)
		}
		defer os.Remove(f.Name())
		defer f.Close()
		levels[i].file = f
		if paged == "1" {
			s := newColdPagedScreen(f, levels[i].target)
			levels[i].directory = s.data
			levels[i].reader = s
			levels[i].writer = newColdPagedWriter(s)
		} else {
			s := newColdDirectoryScreen(f, levels[i].target)
			levels[i].directory = s.data
			levels[i].reader = s
			levels[i].writer = newColdDirectoryWriter(s)
		}
	}
	it, err := snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
	if err != nil {
		b.Fatal(err)
	}
	iteratorClosed := false
	defer func() {
		if !iteratorClosed {
			it.Close()
		}
	}()
	start := time.Now()
	scanned, excluded, opaque := uint64(0), uint64(0), uint64(0)
	var probes []coldDirectoryProbe
	var eligibleProbes uint64
	digest := sha256.New()
	for it.First(); it.Valid(); it.Next() {
		scanned++
		var row nativeURLReceipt
		if err = json.Unmarshal(it.Value(), &row); err != nil || len(it.Key()) != 33 {
			b.Fatal("invalid native receipt", err)
		}
		if layout.Owner(site.Key(row.Host)) != 0 {
			b.Fatal("foreign captured receipt")
		}
		if err = capturedPolicy.check(row, it.Key()); errors.Is(err, protection.ErrBlocked) {
			excluded++
			continue
		} else if err != nil {
			b.Fatal(err)
		}
		if row.URI == "" {
			opaque++
		}
		// A low-bit selector gives nested real-data cohorts spread across the
		// entire high-bit directory. All levels share the same active probes.
		selector := binary.BigEndian.Uint64(it.Key()[25:33]) % counts.Known
		for _, level := range levels {
			if selector < level.target {
				if err = level.writer.addReceipt(it.Key()[1:], row); err != nil {
					b.Fatal(err)
				}
			}
		}
		digest.Write(it.Key())
		if selector < levels[0].target {
			eligibleProbes++
			var p coldDirectoryProbe
			copy(p.key[:], it.Key()[1:])
			p.present, p.row = true, row
			probes = sampleColdDirectoryProbe(probes, p, eligibleProbes, 8192)
		}
	}
	if err = it.Error(); err != nil {
		b.Fatal(err)
	}
	err = it.Close()
	iteratorClosed = true
	if err != nil {
		b.Fatal(err)
	}
	for _, level := range levels {
		if err = level.writer.finish(); err != nil {
			b.Fatal(err)
		}
		count, data := level.writer.stats()
		b.Logf("level_target=%d retained=%d packed_bytes=%d directory_bytes=%d", level.target, count, data, level.directory)
	}
	if len(probes) < 1024 {
		b.Fatalf("insufficient protected identities: scanned=%d eligible=%d opaque=%d excluded=%d samples=%d", scanned, eligibleProbes, opaque, excluded, len(probes))
	}
	policyAfter, _ := json.Marshal(policy.Snapshot())
	if !bytes.Equal(policyBefore, policyAfter) {
		b.Fatal("protection changed during immutable screen build")
	}
	// Deterministic absent probes are verified against the authoritative snapshot.
	present := len(probes)
	for i := 0; i < present; i++ {
		key := sha256.Sum256(append([]byte("cold-directory-absent/"), probes[i].key[:]...))
		_, c, err := snapshot.Get(append([]byte{'U'}, key[:]...))
		if err == nil {
			c.Close()
			b.Fatal("missing probe unexpectedly exists")
		}
		if !errors.Is(err, pebble.ErrNotFound) {
			b.Fatal(err)
		}
		probes = append(probes, coldDirectoryProbe{key: key})
	}
	b.Logf("captured=%d excluded=%d opaque=%d build_seconds=%.6f common_probes=%d logical_keys_sha256=%x", scanned, excluded, opaque, time.Since(start).Seconds(), len(probes), digest.Sum(nil))
	closeSnapshot, closeDB := snapshot.Close(), db.Close()
	setupClosed = true
	if closeSnapshot != nil || closeDB != nil {
		b.Fatal("closing immutable setup", closeSnapshot, closeDB)
	}
	coldCache := os.Getenv("DELVER_NATIVE_COLD_CACHE")
	if coldCache != "" && coldCache != "project-files" {
		b.Fatal("DELVER_NATIVE_COLD_CACHE must be empty or project-files")
	}
	// Confirm only promising screens. This remains a component comparison,
	// never a live-throughput, cold-I/O or durability acceptance claim.
	pairs := 1
	if raw := os.Getenv("DELVER_NATIVE_COLD_PAIRS"); raw != "" {
		pairs, err = strconv.Atoi(raw)
		if err != nil || pairs < 1 || pairs > 5 {
			b.Fatal("DELVER_NATIVE_COLD_PAIRS must be between one and five")
		}
	}
	type coldMode struct {
		name  string
		level int
	}
	modes := []coldMode{{name: "baseline", level: -1}}
	for i, level := range levels {
		name := "partitioned"
		if paged == "1" {
			name = "paged"
		}
		count, _ := level.writer.stats()
		modes = append(modes, coldMode{name: fmt.Sprintf("%s-%d", name, count), level: i})
	}
	modes = append(modes, coldMode{name: "unchanged-control", level: -1})
	for pair := 0; pair < pairs; pair++ {
		ordered := append([]coldMode(nil), modes...)
		if pair%2 != 0 {
			// Reverse baseline/candidate order, leaving the unchanged control last.
			for left, right := 0, len(ordered)-2; left < right; left, right = left+1, right-1 {
				ordered[left], ordered[right] = ordered[right], ordered[left]
			}
		}
		for _, candidate := range ordered {
			b.Run(fmt.Sprintf("pair-%d/%s", pair+1, candidate.name), func(b *testing.B) {
				// Give every baseline/control a fresh decoded block cache. Cold
				// runs additionally evict only this experiment's file-cache pages;
				// actual read_bytes verifies whether advice had physical effect.
				if coldCache != "" {
					var files []*os.File
					for _, level := range levels {
						files = append(files, level.file)
					}
					if err := coldDirectoryEvictProjectPages(shard.Path, files); err != nil {
						b.Fatal(err)
					}
				}
				var phaseDB *pebble.DB
				var phaseSnapshot *pebble.Snapshot
				if candidate.level < 0 {
					var err error
					phaseDB, err = openReadOnly()
					if err != nil {
						b.Fatal(err)
					}
					phaseSnapshot = phaseDB.NewSnapshot()
					defer phaseDB.Close()
					defer phaseSnapshot.Close()
				}
				scratch := make([]byte, 64<<10)
				var failures int
				var misses int64
				if phaseDB != nil {
					misses = phaseDB.Metrics().BlockCache.Misses
				}
				cpu := capturedHistoryCPU(b)
				ioBefore := coldDirectoryProcessIO(b)
				b.ReportAllocs()
				b.ResetTimer()
				for turn := 0; turn < b.N; turn++ {
					for j := 0; j < 128; j++ {
						// A full-period stride spreads reads across the entire capture.
						at := ((turn*128 + j) * 4051) % len(probes)
						p := &probes[at]
						var found bool
						var receipt nativeURLReceipt
						var err error
						if candidate.level >= 0 {
							receipt, found, err = levels[candidate.level].reader.receipt(p.key[:], p.row.Host, p.row.URI, scratch)
						} else {
							var raw []byte
							var c io.Closer
							raw, c, err = phaseSnapshot.Get(append([]byte{'U'}, p.key[:]...))
							if err == nil {
								err = json.Unmarshal(raw, &receipt)
								c.Close()
								found = true
							} else if errors.Is(err, pebble.ErrNotFound) {
								err = nil
							}
						}
						if err != nil || found != p.present || receipt != p.row {
							failures++
						}
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(capturedHistoryCPU(b)-cpu)/float64(b.N), "cpu-ns/op")
				if phaseDB != nil {
					b.ReportMetric(float64(phaseDB.Metrics().BlockCache.Misses-misses)/float64(b.N), "pebble-cache-misses/op")
				}
				ioAfter := coldDirectoryProcessIO(b)
				for _, field := range []string{"read_bytes", "rchar", "syscr"} {
					b.ReportMetric(float64(ioAfter[field]-ioBefore[field])/float64(b.N), field+"/op")
				}
				b.ReportMetric(128, "lookups/op")
				if failures != 0 {
					b.Fatal(fmt.Sprintf("cold screen changed %d decisions", failures))
				}
			})
		}
	}
}
