// Read-only namespace census for isolated, settled captured metadata. It starts
// no workers, opens no policies for update, and emits neither URLs nor values.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"os"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	next "github.com/iakinsey/delver/originfrontier"
)

type count struct{ Records, Bytes int64 }

func namespace(key []byte) string {
	parts := strings.SplitN(string(key), "/", 4)
	if len(parts) < 2 {
		return "other"
	}
	if parts[0] == "family" {
		if len(parts) < 3 {
			return "family/other"
		}
		switch parts[2] {
		case "head", "part", "observation", "prototype", "state", "garbage":
			return "family/" + parts[2]
		default:
			return "family/other"
		}
	}
	switch parts[0] + "/" + parts[1] {
	case "repeated/site", "repeated/page", "repeated/source", "repeated/member", "repeated/coverage", "repeated/bucket", "repeated/band", "repeated/family", "repeated/projection", "trap/family", "trap/band", "trap/blocked", "trap/allow", "trap/gateway", "trap/gateway-member", "trap/evidence-receipt", "trap/outcome-receipt", "trap/projection-receipt", "native/family-directory", "native/repeated-event-mode", "native/repeated-event-receipt", "native/repeated-event-reconcile", "native/repeated-event-band", "native/repeated-source-receipt", "native/repeated-host-routing", "native/family-retired", "native/family-cleanup":
		return parts[0] + "/" + parts[1]
	}
	return "other"
}
func run(path string) error {
	if path == "" {
		return errors.New("-layout must identify an isolated settled capture")
	}
	layout, e := next.ReadLayout(path)
	if e != nil {
		return e
	}
	started := time.Now()
	out := map[string]count{}
	for node, shard := range layout.Shards {
		db, e := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: int64(layout.ShardCacheMiB(node)) << 20})
		if e != nil {
			return e
		}
		e = func() error {
			defer db.Close()
			raw, c, e := db.Get([]byte("owner"))
			if e != nil {
				return e
			}
			valid := string(raw) == shard.Token
			c.Close()
			if !valid {
				return errors.New("capture ownership mismatch")
			}
			it, e := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'Z', 0}, UpperBound: []byte{'Z', 1}})
			if e != nil {
				return e
			}
			defer it.Close()
			for it.First(); it.Valid(); it.Next() {
				if !bytes.HasPrefix(it.Key(), []byte{'Z', 0}) {
					return errors.New("evidence prefix escaped")
				}
				kind := namespace(it.Key()[2:])
				row := out[kind]
				row.Records++
				row.Bytes += int64(len(it.Key()) + len(it.Value()))
				out[kind] = row
			}
			return it.Error()
		}()
		if e != nil {
			return e
		}
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		ReadOnly       bool
		Shards         int
		ElapsedSeconds float64
		Namespaces     map[string]count
	}{true, len(layout.Shards), time.Since(started).Seconds(), out})
}
func main() {
	path := flag.String("layout", "", "isolated captured ownership manifest")
	legacy := flag.String("legacy-path", "", "settled legacy detector store; read-only audit only")
	policyPath := flag.String("policy", "", "current recovery policy JSON for legacy audit")
	flag.Parse()
	if *legacy != "" {
		if *path != "" || *policyPath == "" {
			fmt.Fprintln(os.Stderr, "legacy audit requires policy and no native layout")
			os.Exit(1)
		}
		raw, e := os.ReadFile(*policyPath)
		var policy protection.RecoveryPolicy
		if e == nil {
			e = json.Unmarshal(raw, &policy)
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		result, e := frontier.AuditOfflineDetectors(ctx, *legacy, policy)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		if e = json.NewEncoder(os.Stdout).Encode(result); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	if e := run(*path); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
