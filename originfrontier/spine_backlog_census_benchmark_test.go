package originfrontier

// Explicit network-free census of bounded staged cohorts captured through the
// settled production owner's export. This measures coverage; it never admits,
// acknowledges or fetches work and is not a throughput benchmark.
import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func BenchmarkCapturedBacklogCensus(b *testing.B) {
	root := os.Getenv("DELVER_NATIVE_BACKLOG_CAPTURE")
	if b.N != 1 || os.Getenv("DELVER_NATIVE_BACKLOG_MODE") != "isolated-census" || !strings.HasPrefix(root, "/var/lib/delver-experiments/") {
		b.Fatal("explicit isolated-census mode, private capture and -benchtime=1x required")
	}
	layout, err := ReadLayout(os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"))
	if err != nil {
		b.Fatal(err)
	}
	policy, err := protection.Open(os.Getenv("DELVER_NATIVE_HISTORY_POLICY"))
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	var stores []*SpineStore
	var views []*spineView
	var before []nativeURLCounts
	defer func() {
		for _, view := range views {
			view.reader.release()
		}
		for _, store := range stores {
			store.Close()
		}
	}()
	ctx := context.Background()
	for node, shard := range layout.Shards {
		path, e := filepath.EvalSymlinks(shard.Path)
		if e != nil || path != shard.Path || !strings.HasPrefix(path, "/var/lib/delver-experiments/") {
			b.Fatal("closed isolated shard required", e)
		}
		store, e := OpenSpineStore(path, shard.Token, layout.Buckets(node), layout.CacheMiB/len(layout.Shards), policy)
		if e != nil {
			b.Fatal(e)
		}
		stores = append(stores, store)
		view, e := store.acquireSpineView(true)
		if e != nil {
			b.Fatal(e)
		}
		views = append(views, view)
		counts, e := store.readURLCounts(ctx, "")
		if e != nil {
			b.Fatal(e)
		}
		before = append(before, counts)
	}
	counts := map[string]int64{}
	seen := map[[32]byte]struct{}{}
	var visitedFile *os.File
	var visitedEncoder *json.Encoder
	if output := os.Getenv("DELVER_NATIVE_BACKLOG_VISITED_OUTPUT"); output != "" {
		if !strings.HasPrefix(output, "/var/lib/delver-experiments/") {
			b.Fatal("private derived cohort path required")
		}
		visitedFile, err = os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			b.Fatal(err)
		}
		defer visitedFile.Close()
		visitedEncoder = json.NewEncoder(visitedFile)
	}
	start := time.Now()
	for _, prefix := range []string{"0", "4", "8", "c"} {
		file, err := os.Open(filepath.Join(root, "staged-"+prefix+".jsonl"))
		if err != nil {
			b.Fatal(err)
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			counts["input"]++
			if counts["input"] > 200000 {
				file.Close()
				b.Fatal("bounded cohort census requires at most 200,000 records")
			}
			var row frontier.ReplayStagedRecord
			decoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
			decoder.DisallowUnknownFields()
			if err = decoder.Decode(&row); err != nil {
				file.Close()
				b.Fatal(err)
			}
			var trailing interface{}
			if decoder.Decode(&trailing) != io.EOF {
				file.Close()
				b.Fatal("trailing cohort data")
			}
			uri, err := frontier.Normalize(row.Request.URI, "")
			if err != nil || uri != row.Canonical {
				file.Close()
				b.Fatal("cohort URL identity changed", err)
			}
			_, host, err := report.Normalize(uri)
			if err != nil {
				file.Close()
				b.Fatal(err)
			}
			blocked := false
			for _, ref := range []string{uri, row.Request.Origin, row.Request.ScopeRoot} {
				if err := policy.Check(ref); errors.Is(err, protection.ErrBlocked) {
					blocked = true
				} else if err != nil {
					file.Close()
					b.Fatal(err)
				}
			}
			if blocked {
				counts["current_policy_blocked"]++
				continue
			}
			hash := sha256.Sum256([]byte(uri))
			if _, ok := seen[hash]; ok {
				counts["duplicate_input"]++
			} else {
				seen[hash] = struct{}{}
			}
			node := layout.Owner(site.Key(uri))
			key := nativeURLKey(uri)
			view := views[node]
			var receipt nativeURLReceipt
			present, cached := false, false
			if view.cold != nil {
				receipt, present, cached = view.cold.receipt(key, host, uri)
			}
			if cached {
				counts["cold_cache_answers"]++
			}
			if !cached {
				raw, closer, e := view.reader.Get(key)
				if errors.Is(e, pebble.ErrNotFound) {
					counts["missing"]++
					continue
				}
				if e != nil {
					file.Close()
					b.Fatal(e)
				}
				err = json.Unmarshal(raw, &receipt)
				closer.Close()
				if err != nil {
					file.Close()
					b.Fatal(err)
				}
				present = true
			}
			if !present {
				counts["missing"]++
				continue
			}
			if receipt.URI != "" && receipt.URI != uri {
				file.Close()
				b.Fatal("receipt identity mismatch")
			}
			if receipt.Responded {
				if receipt.URI == "" {
					counts["visited_hash_only"]++
				} else {
					counts["visited_exact"]++
					if visitedEncoder != nil {
						if err := visitedEncoder.Encode(row); err != nil {
							file.Close()
							b.Fatal(err)
						}
					}
				}
			} else {
				counts["known_unvisited"]++
			}
		}
		if err := errors.Join(scanner.Err(), file.Close()); err != nil {
			b.Fatal(err)
		}
	}
	for node, store := range stores {
		after, err := store.readURLCounts(ctx, "")
		if err != nil || after != before[node] {
			b.Fatal("census changed source URL counts", err)
		}
	}
	if visitedFile != nil {
		if err := visitedFile.Sync(); err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("coverage=%s elapsed=%s policy=%s no_mutations=true no_network=true", mustBacklogCensusJSON(counts), time.Since(start), policy.DestinationDigest())
}

func mustBacklogCensusJSON(v map[string]int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
