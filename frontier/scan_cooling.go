package frontier

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/dgraph-io/badger/v3"
)

// Scheduling keys already contain the URL. Read cooldown eligibility before
// loading the full candidate; a cooling origin can have thousands of pending
// paths, but none needs a value-log read or JSON decode on this pass.
func schedulingURI(key, prefix string, diverse bool) (string, error) {
	rest := strings.TrimPrefix(key, prefix)
	fields := 2
	if diverse {
		fields++
	}
	for i := 0; i < fields; i++ {
		_, tail, ok := strings.Cut(rest, "/")
		if !ok {
			return "", fmt.Errorf("invalid scheduling key")
		}
		rest = tail
	}
	return rest, nil
}

func coolingURI(tx *badger.Txn, uri string, now int64, cache map[string]bool) (bool, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return false, err
	}
	if blocked, ok := cache[u.Host]; ok {
		return blocked, nil
	}
	var next int64
	if err := repeatedRead(tx, "cool/"+u.Host, &next); err != nil {
		return false, err
	}
	blocked := next > now
	cache[u.Host] = blocked
	return blocked, nil
}

// Site counts and scheduling keys are read in the same transaction. A site with
// no outstanding work can contain arbitrarily many historical tombstones, but
// cannot contain a runnable sibling origin. Seek past that group in one step.
func emptySchedulingSite(tx *badger.Txn, key, prefix string, cache map[string]bool) (string, bool, error) {
	name, _, ok := strings.Cut(strings.TrimPrefix(key, prefix), "/")
	if !ok || name == "" {
		return "", false, fmt.Errorf("invalid site scheduling key")
	}
	empty, known := cache[name]
	if !known {
		var pending int
		if err := repeatedRead(tx, "site_pending/"+name, &pending); err != nil {
			return "", false, err
		}
		empty = pending == 0
		cache[name] = empty
	}
	return prefix + name + "/\xff", empty, nil
}

// Missing legacy metadata is unknown, not proof of an empty index. A recorded
// zero is authoritative in the same snapshot as its scheduling records.
func emptySchedulingCounter(tx *badger.Txn, key string) (bool, error) {
	var n int64
	err := read(tx, key, &n)
	if err == badger.ErrKeyNotFound {
		return false, nil
	}
	return err == nil && n == 0, err
}
