package originfrontier

// This component screen compares exact URL-accounting writes only. It is not
// an alternative frontier, an end-to-end benchmark, or a deployable ledger.
// Input is the closed, protected report fixture; no network access is needed.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	_ "github.com/mattn/go-sqlite3"
)

type membershipScreenRow struct {
	key     []byte
	host    int64
	visited bool
}
type membershipScreenCounts struct{ known, visited uint64 }

func BenchmarkURLMembershipStorageScreen(b *testing.B) {
	source := os.Getenv("DELVER_MEMBERSHIP_FIXTURE")
	engine := os.Getenv("DELVER_MEMBERSHIP_ENGINE")
	if source == "" || (engine != "sqlite" && engine != "pebble") {
		b.Fatal("set DELVER_MEMBERSHIP_FIXTURE to a closed protected report SQLite fixture and DELVER_MEMBERSHIP_ENGINE=sqlite|pebble")
	}
	db, e := sql.Open("sqlite3", "file:"+source+"?mode=ro&immutable=1")
	if e != nil {
		b.Fatal(e)
	}
	rows, e := db.Query(`SELECT key,host,responded FROM urls ORDER BY key`)
	if e != nil {
		b.Fatal(e)
	}
	var input []membershipScreenRow
	for rows.Next() {
		var r membershipScreenRow
		if e = rows.Scan(&r.key, &r.host, &r.visited); e != nil {
			b.Fatal(e)
		}
		r.key = bytes.Clone(r.key)
		if len(r.key) != 32 || r.host <= 0 {
			b.Fatal("invalid captured receipt")
		}
		input = append(input, r)
	}
	if e = rows.Err(); e != nil {
		b.Fatal(e)
	}
	rows.Close()
	db.Close()
	if len(input) < 100000 {
		b.Fatal("captured working set must exceed100000 URL receipts")
	}
	var initial, remaining []membershipScreenRow
	for i, r := range input {
		if i%2 == 0 {
			initial = append(initial, r)
		} else {
			remaining = append(remaining, r)
		}
	}
	// Spread accesses across the captured hash space. A sorted prefix would
	// fit in cache and would not reproduce the live scattered-write pattern.
	rng := rand.New(rand.NewSource(579))
	rng.Shuffle(len(remaining), func(i, j int) { remaining[i], remaining[j] = remaining[j], remaining[i] })
	visits := append([]membershipScreenRow(nil), initial...)
	rng.Shuffle(len(visits), func(i, j int) { visits[i], visits[j] = visits[j], visits[i] })
	const changes = 10000
	work := append([]membershipScreenRow(nil), remaining[:changes]...)
	for _, r := range visits[:changes] {
		r.visited = true
		work = append(work, r)
	}
	work = append(work, work[:changes]...)
	for repetition := 0; repetition < b.N; repetition++ {
		root := b.TempDir()
		ctx := context.Background()
		var native *pebble.DB
		var ledger *sql.DB
		var cache *pebble.Cache
		if engine == "sqlite" {
			ledger, e = sql.Open("sqlite3", "file:"+filepath.Join(root, "ledger.sqlite")+"?_journal_mode=WAL&_synchronous=FULL&_cache_size=-2048")
			if e != nil {
				b.Fatal(e)
			}
			ledger.SetMaxOpenConns(1)
			_, e = ledger.Exec(`CREATE TABLE urls(key BLOB PRIMARY KEY,host INTEGER NOT NULL,responded INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID; CREATE TABLE hosts(id INTEGER PRIMARY KEY,known INTEGER NOT NULL DEFAULT 0,visited INTEGER NOT NULL DEFAULT 0); CREATE TABLE meta(id INTEGER PRIMARY KEY,known INTEGER NOT NULL DEFAULT 0,visited INTEGER NOT NULL DEFAULT 0); INSERT INTO meta VALUES(1,0,0); CREATE TRIGGER new_url AFTER INSERT ON urls BEGIN UPDATE meta SET known=known+1 WHERE id=1; UPDATE hosts SET known=known+1 WHERE id=NEW.host; END; CREATE TRIGGER received AFTER UPDATE OF responded ON urls WHEN OLD.responded=0 AND NEW.responded=1 BEGIN UPDATE meta SET visited=visited+1 WHERE id=1; UPDATE hosts SET visited=visited+1 WHERE id=NEW.host; END;`)
			if e != nil {
				b.Fatal(e)
			}
		} else {
			cache = pebble.NewCache(2 << 20)
			native, e = pebble.Open(filepath.Join(root, "ledger.pebble"), &pebble.Options{Cache: cache, MemTableSize: 512 << 10})
			if e != nil {
				b.Fatal(e)
			}
		}
		apply := func(group []membershipScreenRow) error {
			if ledger != nil {
				tx, err := ledger.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				hs, err := tx.Prepare(`INSERT OR IGNORE INTO hosts(id) VALUES(?)`)
				if err != nil {
					return err
				}
				defer hs.Close()
				ins, err := tx.Prepare(`INSERT OR IGNORE INTO urls(key,host) VALUES(?,?)`)
				if err != nil {
					return err
				}
				defer ins.Close()
				visit, err := tx.Prepare(`UPDATE urls SET responded=1 WHERE key=? AND responded=0`)
				if err != nil {
					return err
				}
				defer visit.Close()
				for _, r := range group {
					if _, err = hs.Exec(r.host); err != nil {
						return err
					}
					if _, err = ins.Exec(r.key, r.host); err != nil {
						return err
					}
					if r.visited {
						if _, err = visit.Exec(r.key); err != nil {
							return err
						}
					}
				}
				return tx.Commit()
			}
			batch := native.NewIndexedBatch()
			defer batch.Close()
			deltas := map[int64]membershipScreenCounts{}
			var total membershipScreenCounts
			for _, r := range group {
				key := append([]byte{'u'}, r.key...)
				raw, c, err := batch.Get(key)
				present := err == nil
				if err != nil && err != pebble.ErrNotFound {
					return err
				}
				var previous bool
				if present {
					if len(raw) != 9 || int64(binary.BigEndian.Uint64(raw)) != r.host {
						c.Close()
						return fmt.Errorf("receipt ownership changed")
					}
					previous = raw[8] != 0
					c.Close()
				}
				d := deltas[r.host]
				if !present {
					d.known++
					total.known++
				}
				if r.visited && !previous {
					d.visited++
					total.visited++
				}
				deltas[r.host] = d
				if !present || r.visited && !previous {
					var value [9]byte
					binary.BigEndian.PutUint64(value[:8], uint64(r.host))
					if previous || r.visited {
						value[8] = 1
					}
					if err = batch.Set(key, value[:], nil); err != nil {
						return err
					}
				}
			}
			for host, d := range deltas {
				if d.known+d.visited == 0 {
					continue
				}
				key := make([]byte, 9)
				key[0] = 'h'
				binary.BigEndian.PutUint64(key[1:], uint64(host))
				var counts [16]byte
				raw, c, err := batch.Get(key)
				if err == nil {
					copy(counts[:], raw)
					c.Close()
				} else if err != pebble.ErrNotFound {
					return err
				}
				binary.BigEndian.PutUint64(counts[:8], binary.BigEndian.Uint64(counts[:8])+d.known)
				binary.BigEndian.PutUint64(counts[8:], binary.BigEndian.Uint64(counts[8:])+d.visited)
				if err = batch.Set(key, counts[:], nil); err != nil {
					return err
				}
			}
			if total.known+total.visited != 0 {
				var counts [16]byte
				raw, c, err := batch.Get([]byte("meta"))
				if err == nil {
					copy(counts[:], raw)
					c.Close()
				} else if err != pebble.ErrNotFound {
					return err
				}
				binary.BigEndian.PutUint64(counts[:8], binary.BigEndian.Uint64(counts[:8])+total.known)
				binary.BigEndian.PutUint64(counts[8:], binary.BigEndian.Uint64(counts[8:])+total.visited)
				if err = batch.Set([]byte("meta"), counts[:], nil); err != nil {
					return err
				}
			}
			return batch.Commit(pebble.Sync)
		}
		// Preparation is outside the timed interval, for both engines.
		for at := 0; at < len(initial); at += 4096 {
			if e = apply(initial[at:min(len(initial), at+4096)]); e != nil {
				b.Fatal(e)
			}
		}
		samples := []float64{}
		started := time.Now()
		for at := 0; at < len(work); at += 128 {
			group := append([]membershipScreenRow(nil), work[at:min(len(work), at+128)]...)
			sort.Slice(group, func(i, j int) bool { return bytes.Compare(group[i].key, group[j].key) < 0 })
			t := time.Now()
			if e = apply(group); e != nil {
				b.Fatal(e)
			}
			samples = append(samples, float64(time.Since(t))/float64(time.Millisecond))
		}
		elapsed := time.Since(started)
		// Reopen before comparing, so the check covers persisted state rather
		// than just the writer's current in-memory view.
		if ledger != nil {
			if e = ledger.Close(); e != nil {
				b.Fatal(e)
			}
			ledger, e = sql.Open("sqlite3", "file:"+filepath.Join(root, "ledger.sqlite")+"?mode=ro")
			if e != nil {
				b.Fatal(e)
			}
			ledger.SetMaxOpenConns(1)
		} else {
			if e = native.Close(); e != nil {
				b.Fatal(e)
			}
			native, e = pebble.Open(filepath.Join(root, "ledger.pebble"), &pebble.Options{Cache: cache, MemTableSize: 512 << 10})
			if e != nil {
				b.Fatal(e)
			}
		}
		sort.Float64s(samples)
		expected := map[string]membershipScreenRow{}
		for _, r := range initial {
			expected[string(r.key)] = r
		}
		for _, r := range work {
			old, ok := expected[string(r.key)]
			if ok {
				r.visited = r.visited || old.visited
			}
			expected[string(r.key)] = r
		}
		actual := map[string]membershipScreenRow{}
		if ledger != nil {
			rs, err := ledger.Query(`SELECT key,host,responded FROM urls`)
			if err != nil {
				b.Fatal(err)
			}
			for rs.Next() {
				var r membershipScreenRow
				if err = rs.Scan(&r.key, &r.host, &r.visited); err != nil {
					b.Fatal(err)
				}
				actual[string(r.key)] = r
			}
			if err = rs.Err(); err != nil {
				b.Fatal(err)
			}
			rs.Close()
		} else {
			it, err := native.NewIter(&pebble.IterOptions{LowerBound: []byte{'u'}, UpperBound: []byte{'v'}})
			if err != nil {
				b.Fatal(err)
			}
			for it.First(); it.Valid(); it.Next() {
				v := it.Value()
				actual[string(it.Key()[1:])] = membershipScreenRow{host: int64(binary.BigEndian.Uint64(v[:8])), visited: v[8] != 0}
			}
			if err = it.Error(); err != nil {
				b.Fatal(err)
			}
			it.Close()
		}
		if len(actual) != len(expected) {
			b.Fatal("membership count mismatch", len(actual), len(expected))
		}
		keys := make([]string, 0, len(expected))
		hc := map[int64]membershipScreenCounts{}
		var tc membershipScreenCounts
		for key, want := range expected {
			got, ok := actual[key]
			if !ok || got.host != want.host || got.visited != want.visited {
				b.Fatal("membership replay mismatch")
			}
			keys = append(keys, key)
			v := hc[want.host]
			v.known++
			tc.known++
			if want.visited {
				v.visited++
				tc.visited++
			}
			hc[want.host] = v
		}
		sort.Strings(keys)
		h := sha256.New()
		for _, key := range keys {
			h.Write([]byte(key))
			r := expected[key]
			var value [9]byte
			binary.BigEndian.PutUint64(value[:8], uint64(r.host))
			if r.visited {
				value[8] = 1
			}
			h.Write(value[:])
		}
		if ledger != nil {
			for host, want := range hc {
				var got membershipScreenCounts
				if e = ledger.QueryRow(`SELECT known,visited FROM hosts WHERE id=?`, host).Scan(&got.known, &got.visited); e != nil || got != want {
					b.Fatal("host count mismatch", e)
				}
			}
			var got membershipScreenCounts
			if e = ledger.QueryRow(`SELECT known,visited FROM meta WHERE id=1`).Scan(&got.known, &got.visited); e != nil || got != tc {
				b.Fatal("total mismatch", e)
			}
		} else {
			for host, want := range hc {
				key := make([]byte, 9)
				key[0] = 'h'
				binary.BigEndian.PutUint64(key[1:], uint64(host))
				raw, c, err := native.Get(key)
				if err != nil {
					b.Fatal(err)
				}
				got := membershipScreenCounts{binary.BigEndian.Uint64(raw[:8]), binary.BigEndian.Uint64(raw[8:])}
				c.Close()
				if got != want {
					b.Fatal("host count mismatch")
				}
			}
			raw, c, err := native.Get([]byte("meta"))
			if err != nil {
				b.Fatal(err)
			}
			got := membershipScreenCounts{binary.BigEndian.Uint64(raw[:8]), binary.BigEndian.Uint64(raw[8:])}
			c.Close()
			if got != tc {
				b.Fatal("total mismatch")
			}
		}
		result := map[string]interface{}{"engine": engine, "workload": "uniform captured receipts, sorted within128-record batches", "scope": "exact URL membership and counter component only; not pipeline or protection/migration acceptance", "source_receipts": len(input), "initial_receipts": len(initial), "mutations": len(work), "final_receipts": len(actual), "final_logical_sha256": hex.EncodeToString(h.Sum(nil)), "host_counter_parity": true, "restart_parity": true, "elapsed_seconds": elapsed.Seconds(), "operations_per_second": float64(len(work)) / elapsed.Seconds(), "transactions": len(samples), "p50_ms": samples[(len(samples)-1)/2], "p99_ms": samples[(len(samples)*99+99)/100-1], "max_ms": samples[len(samples)-1]}
		raw, _ := json.Marshal(result)
		fmt.Println("MEMBERSHIP_SCREEN " + string(raw))
		if ledger != nil {
			ledger.Close()
		} else {
			native.Close()
			cache.Unref()
		}
	}
}
