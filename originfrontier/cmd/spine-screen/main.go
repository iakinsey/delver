package main

// Offline critical-operation screen on a verified production metadata capture.
// It makes no network requests and does not assert worker/pipeline acceptance.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"database/sql"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

type group struct{ work []next.Work }

func recordHash(work []next.Work, out *[][32]byte) {
	for _, w := range work {
		raw, _ := json.Marshal(w)
		*out = append(*out, sha256.Sum256(raw))
	}
}
func digest(records [][32]byte) string {
	sort.Slice(records, func(i, j int) bool { return bytes.Compare(records[i][:], records[j][:]) < 0 })
	h := sha256.New()
	for _, record := range records {
		h.Write(record[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}
func run() error {
	root := flag.String("root", "", "fresh isolated directory")
	backend := flag.String("backend", "resident-spine", "resident-spine, sql-pages, effects-separate or effects-joint")
	policyFile := flag.String("policy", "", "copied protection database")
	policyDigest := flag.String("policy-digest", "", "expected current protection digest")
	projection := flag.String("projection", "", "verified capture projection")
	projectionHash := flag.String("projection-sha256", "", "capture projection hash")
	ownersHash := flag.String("owners-sha256", "", "source owners hash")
	recordsHash := flag.String("records-sha256", "", "source records hash")
	shards := flag.Int("shards", 4, "physical owners: 1, 2, 4 or 8")
	flag.Parse()
	path, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(path, "/var/lib/delver-experiments/") || (*backend != "resident-spine" && *backend != "sql-pages" && *backend != "effects-separate" && *backend != "effects-joint") {
		return errors.New("isolated root and supported backend required")
	}
	if _, err = os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("screen destination must not exist")
	}
	if len(*policyDigest) != 64 {
		return errors.New("verified protection digest required")
	}
	policy, err := protection.Open(*policyFile)
	if err != nil {
		return err
	}
	defer policy.Close()
	if policy.RecoveryPolicy().Digest != *policyDigest {
		return errors.New("protection revision changed")
	}
	ctx := context.Background()
	cores, counts, err := capture.LoadProjection(ctx, *projection, *projectionHash, capture.Spec{Shards: *shards, RememberHistory: true, OwnersSHA256: *ownersHash, RecordsSHA256: *recordsHash}, *policyDigest)
	if err != nil {
		return err
	}
	groups := make([][]group, len(cores))
	var records int
	for owner, core := range cores {
		rows := core.Snapshot()
		for at := 0; at < len(rows); at += 128 {
			end := min(at+128, len(rows))
			groups[owner] = append(groups[owner], group{rows[at:end]})
			records += end - at
		}

	}
	cores = nil
	runtime.GC()
	layout, err := next.NewLayout(path, *shards)
	if err != nil {
		return err
	}
	if err = next.WriteLayout(filepath.Join(path, "ownership.json"), layout); err != nil {
		return err
	}
	var reporter *report.Store
	if strings.HasPrefix(*backend, "effects-") {
		reporter, err = report.Open(filepath.Join(path, "report.sqlite"), false)
		if err != nil {
			return err
		}
		defer reporter.Close()
		reporter.SetProtection(policy)
	}
	type result struct {
		WriteMetrics                       map[string]int64
		Owner, Records, Pages              int
		Seconds                            float64
		CriticalSeconds, ProjectionSeconds float64
		ProjectionPassMilliseconds         []float64
		InputHash, OutputHash              string
		Error                              string
	}
	done := make(chan result, *shards)
	start := time.Now()
	for owner, shard := range layout.Shards {
		go func(owner int, shard next.PhysicalShard) {
			r := result{Owner: owner}
			defer func() { done <- r }()
			var input, output [][32]byte
			fail := func(e error) {
				if e != nil {
					r.Error = e.Error()
				}
			}
			if *backend != "sql-pages" {
				store, e := next.OpenSpineStore(shard.Path, shard.Token, layout.Buckets(owner), layout.CacheMiB / *shards, policy)
				if e != nil {
					fail(e)
					return
				}
				at := time.Now()
				pages := make([]next.SpinePage, 0, len(groups[owner]))
				for i, g := range groups[owner] {
					recordHash(g.work, &input)
					var added []next.SpinePage
					id := fmt.Sprintf("capture-%d-%d", owner, i)
					var edges []report.URL
					if reporter != nil {
						for _, w := range g.work {
							edges = append(edges, report.URL{URI: w.URL, Origin: w.Source})
						}
					}
					if *backend == "effects-joint" {
						var effect next.ReportEffect
						effect, e = store.CommitEffects(ctx, next.NativeEffects{Identity: id, Work: g.work, Edges: edges})
						for _, sequence := range effect.Pages {
							added = append(added, next.SpinePage{Sequence: sequence})
						}
					} else {
						if reporter != nil {
							e = reporter.Discover(ctx, edges)
						}
						if e == nil {
							added, e = store.Append(ctx, id, g.work)
						}
					}
					if e != nil {
						break
					}
					pages = append(pages, added...)
					r.Records += len(g.work)
				}
				r.CriticalSeconds = time.Since(at).Seconds()
				if e == nil && *backend == "effects-joint" {
					projectedAt := time.Now()
					cursor := uint64(0)
					var pending []report.URL
					flush := func() error {
						started := time.Now()
						err := reporter.Discover(ctx, pending)
						r.ProjectionPassMilliseconds = append(r.ProjectionPassMilliseconds, float64(time.Since(started).Nanoseconds())/1e6)
						pending = nil
						return err
					}
					for e == nil {
						var events []next.ReportEffect
						events, e = store.ReportEffects(ctx, cursor, 128)
						if e != nil || len(events) == 0 {
							break
						}
						for _, event := range events {
							for _, edge := range event.Edges {
								pending = append(pending, edge)
								if len(pending) == 2048 {
									e = flush()
									if e != nil {
										break
									}
								}
							}
							if e != nil {
								break
							}
							cursor = event.Sequence
						}
					}
					if e == nil && len(pending) > 0 {
						e = flush()
					}
					r.ProjectionSeconds = time.Since(projectedAt).Seconds()
				}
				r.Seconds = time.Since(at).Seconds()
				r.WriteMetrics = store.WriteMetrics()
				r.Pages = len(pages)
				if e == nil {
					e = store.VerifyCounters()
				}
				closeErr := store.Close()
				if e == nil {
					e = closeErr
				}
				if e != nil {
					fail(e)
					return
				}
				store, e = next.OpenSpineStore(shard.Path, shard.Token, layout.Buckets(owner), layout.CacheMiB / *shards, policy)
				if e != nil {
					fail(e)
					return
				}
				for _, page := range pages {
					var frame next.PageEvent
					frame, e = store.Frame(ctx, page.Sequence)
					if e != nil {
						break
					}
					recordHash(frame.Work, &output)
				}
				closeErr = store.Close()
				if e == nil {
					e = closeErr
				}
				fail(e)
			} else {
				store, e := next.OpenPageEvents(ctx, shard.Path, shard.Token, layout.Buckets(owner), layout.CacheMiB / *shards, policy)
				if e != nil {
					fail(e)
					return
				}
				at := time.Now()
				var pages []next.PageEvent
				for i, g := range groups[owner] {
					recordHash(g.work, &input)
					var page next.PageEvent
					page, e = store.Append(ctx, fmt.Sprintf("capture-%d-%d", owner, i), g.work)
					if e != nil {
						break
					}
					pages = append(pages, page)
					r.Records += len(g.work)
				}
				r.Seconds = time.Since(at).Seconds()
				r.Pages = len(pages)
				closeErr := store.Close()
				if e == nil {
					e = closeErr
				}
				if e != nil {
					fail(e)
					return
				}
				store, e = next.OpenPageEvents(ctx, shard.Path, shard.Token, layout.Buckets(owner), layout.CacheMiB / *shards, policy)
				if e != nil {
					fail(e)
					return
				}
				for _, page := range pages {
					var frame next.PageEvent
					frame, e = store.Frame(ctx, page.Sequence)
					if e != nil {
						break
					}
					recordHash(frame.Work, &output)
				}
				closeErr = store.Close()
				if e == nil {
					e = closeErr
				}
				fail(e)
			}
			r.InputHash = digest(input)
			r.OutputHash = digest(output)
			if r.InputHash != r.OutputHash && r.Error == "" {
				r.Error = "capture metadata changed across replay"
			}
		}(owner, shard)
	}
	results := make([]result, 0, *shards)
	failed := false
	for range layout.Shards {
		r := <-done
		results = append(results, r)
		failed = failed || r.Error != ""
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Owner < results[j].Owner })
	evidence := map[string]interface{}{"scope": "offline critical operations only; no HTTP, family engine, queue lifecycle or pipeline acceptance", "backend": *backend, "records": records, "source": counts, "shards": *shards, "protection_digest": *policyDigest, "elapsed_seconds": time.Since(start).Seconds(), "owners": results, "passed": !failed}
	if reporter != nil {
		if err = reporter.Close(); err != nil {
			return err
		}
		db, err := sql.Open("sqlite3", filepath.Join(path, "report.sqlite")+"?mode=ro")
		if err != nil {
			return err
		}
		defer db.Close()
		h := sha256.New()
		for _, query := range []string{
			"SELECT hex(u.key),h.name,u.responded FROM urls u JOIN hosts h ON h.id=u.host ORDER BY u.key",
			"SELECT a.name,b.name,0 FROM edges e JOIN hosts a ON a.id=e.source JOIN hosts b ON b.id=e.target ORDER BY a.name,b.name",
		} {
			rows, err := db.QueryContext(ctx, query)
			if err != nil {
				return err
			}
			for rows.Next() {
				var a, b string
				var n int
				if err = rows.Scan(&a, &b, &n); err != nil {
					rows.Close()
					return err
				}
				raw, _ := json.Marshal([]interface{}{a, b, n})
				h.Write(raw)
				h.Write([]byte{10})
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		evidence["report_logical_hash"] = hex.EncodeToString(h.Sum(nil))
		evidence["projection_note"] = "joint-mode projection is drained after each owner write phase; this is an offline durability screen, NOT a sustained pipeline/debt test"
	}
	raw, _ := json.MarshalIndent(evidence, "", "  ")
	if err = os.WriteFile(filepath.Join(path, "result.json"), raw, 0600); err != nil {
		return err
	}
	fmt.Println(string(raw))
	if failed {
		return errors.New("critical-operation comparison failed")
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
