package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
)

// prepareCold constructs an unpublished, isolated cold-metadata fixture. Every
// batch uses synchronous commits. No workers run or acknowledge deliveries.
func prepareCold(input, output, rulesPath, source string, count int, policy protection.RecoveryPolicy, resume bool) (err error) {
	if source == "" {
		return errors.New("verified input SHA256 required for cold preparation")
	}
	if !resume {
		if err = os.Mkdir(output, 0700); err != nil {
			return err
		}
	} else {
		if info, e := os.Stat(output); e != nil || !info.IsDir() {
			return errors.New("existing incomplete cold preparation required")
		}
		if _, e := os.Stat(filepath.Join(output, "complete.json")); e == nil {
			return errors.New("cold preparation already complete")
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	raw, err := os.ReadFile(rulesPath)
	if err != nil {
		return err
	}
	var rules protection.State
	if err = json.Unmarshal(raw, &rules); err != nil {
		return err
	}
	policyPath := filepath.Join(output, "policy.sqlite")
	if !resume {
		if err = protection.CreateReplayPolicy(policyPath, rules, policy); err != nil {
			return err
		}
	}
	p, err := protection.Open(policyPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.Close()) }()
	ruleBytes, _ := json.Marshal(struct {
		Version int
		Rules   []protection.Rule
	}{rules.RulesVersion, rules.Rules})
	expectedRules := fmt.Sprintf("%x", sha256.Sum256(ruleBytes))
	if p.RecoveryPolicy().Digest != policy.Digest || p.Configuration().RulesVersion != rules.RulesVersion || p.RulesDigest() != expectedRules || p.Configuration().InspectionMiB != rules.InspectionMiB {
		return fmt.Errorf("cold preparation protection changed: destinations=%t schema=%t rules=%t inspection=%d/%d", p.RecoveryPolicy().Digest == policy.Digest, p.Configuration().RulesVersion == rules.RulesVersion, p.RulesDigest() == expectedRules, p.Configuration().InspectionMiB, rules.InspectionMiB)
	}
	manifest, err := lab.NewManifest("pebble", source, count, 32<<20)
	if err != nil {
		return err
	}
	var database *lab.Lab
	if resume {
		raw, e := os.ReadFile(filepath.Join(output, "cold", "manifest.json"))
		if e != nil {
			return e
		}
		var actual lab.Manifest
		if e = json.Unmarshal(raw, &actual); e != nil {
			return e
		}
		if !reflect.DeepEqual(actual, manifest) {
			return errors.New("cold preparation source/ownership/cache changed")
		}
		database, err = lab.Open(filepath.Join(output, "cold"))
	} else {
		database, err = lab.Create(filepath.Join(output, "cold"), manifest)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, database.Close()) }()
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	scan := bufio.NewScanner(io.TeeReader(f, hash))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	groups := make([][]lab.Pending, count)
	pages := make([]int, count)
	var records int64
	last := time.Now()
	start := last
	flush := func(shard int) error {
		if len(groups[shard]) == 0 {
			return nil
		}
		page := groups[shard]
		owner := manifest.Owners[shard]
		err := database.WithOwner(owner, func(e lab.Engine) error {
			return lab.ImportResidentRecords(context.Background(), e, fmt.Sprintf("%s/%d/%d", source, shard, pages[shard]), page, p)
		})
		if err != nil {
			return err
		}
		pages[shard]++
		groups[shard] = nil
		if time.Since(last) > 5*time.Second {
			if err = checkColdSpace(output); err != nil {
				return err
			}
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "cold_metadata_import", "records_read": records, "seconds": time.Since(start).Seconds()})
			last = time.Now()
		}
		return nil
	}
	for scan.Scan() {
		var row lab.Pending
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			return err
		}
		owner, err := manifest.RouteCanonicalSite(row.Site)
		if err != nil {
			return err
		}
		groups[owner.Shard] = append(groups[owner.Shard], row)
		records++
		if len(groups[owner.Shard]) == 63 {
			if err = flush(owner.Shard); err != nil {
				return err
			}
		}
	}
	if err = scan.Err(); err != nil {
		return err
	}
	for i := range groups {
		if err = flush(i); err != nil {
			return err
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != source {
		return errors.New("cold input checksum mismatch; unpublished fixture incomplete")
	}
	if err = database.Close(); err != nil {
		return err
	}
	proof := map[string]interface{}{"complete": true, "scope": "closed isolated cold request/lifecycle fixture only; no worker migration or durable production acknowledgment", "resumed": resume, "source_sha256": source, "records": records, "shards": count, "database_cache_budget_bytes": 32 << 20, "policy_digest": policy.Digest, "elapsed_seconds": time.Since(start).Seconds()}
	encoded, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	path := filepath.Join(output, "complete.json")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = file.Write(encoded); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	dir, err := os.Open(output)
	if err != nil {
		return err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(proof)
}
func checkColdSpace(path string) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return err
	}
	if uint64(stat.Bavail)*uint64(stat.Bsize) < 512<<20 {
		return errors.New("isolated cold fixture free-space floor reached")
	}
	return nil
}
