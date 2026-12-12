package frontiercodec

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

func ownerLocalEvidenceKey(k string) bool {
	return k == "native/outcome-counts" || strings.HasPrefix(k, "repeated/coverage/") || strings.HasPrefix(k, "repeated/projection/") || strings.HasPrefix(k, "native/evidence-outbox/") || k == "native/evidence-routing" || k == "native/evidence-outbox-sequence" || k == "native/detector-activated"
}

func ownedEvidenceGuardKey(owner Owner, key []byte) string {
	guard := evidenceGuardKey(key)
	if ownerLocalEvidenceKey(string(key)) {
		return fmt.Sprintf("owner:%d:%s", owner.Shard, guard)
	}
	return guard
}

type evidenceKeyLock struct {
	mu         sync.RWMutex
	references int
	version    atomic.Uint64
	exhausted  atomic.Bool
}

// Structural ranges share read ownership; only adding/removing one of their
// references needs write ownership. Immutable family parts share the family's
// logical guard. Ordinary calculations for different families can therefore
// validate ranges without acquiring every physical shard's writer lock.
func evidenceGuardKey(key []byte) string {
	k := string(key)
	if strings.HasPrefix(k, "native/family-retired/") {
		fields := strings.SplitN(strings.TrimPrefix(k, "native/family-retired/"), "/", 2)
		return "family:" + fields[0]
	}
	if strings.HasPrefix(k, "native/family-directory/") {
		return "family:" + strings.TrimPrefix(k, "native/family-directory/")
	}
	if strings.HasPrefix(k, "family/") {
		parts := strings.SplitN(k, "/", 3)
		if len(parts) == 3 {
			return "family:" + parts[1]
		}
	}
	if strings.HasPrefix(k, "trap/band/") || strings.HasPrefix(k, "repeated/band/") {
		if strings.HasSuffix(k, "/") {
			return "band:" + k
		}
		if at := strings.LastIndexByte(k, '/'); at >= 0 {
			return "band:" + k[:at+1]
		}
	}
	return "key:" + k
}
func (l *Lab) lockEvidenceKeys(op checkedOperation) func() {
	writes := map[string]bool{}
	for id, status := range op.EligibilityUpdates {
		if l.eligibilityChanges(id, status) {
			writes[evidenceGuardKey(eligibilityGuard(id))] = true
		}
	}
	for _, read := range op.Reads {
		key := ownedEvidenceGuardKey(read.Owner, read.Key)
		if _, ok := writes[key]; !ok {
			writes[key] = false
		}
	}
	for _, part := range op.Parts {
		for _, row := range part.Mutations {
			writes[ownedEvidenceGuardKey(part.Owner, row.Key)] = true
		}
	}
	keys := make([]string, 0, len(writes))
	for key := range writes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	l.operationMu.Lock()
	if l.evidenceKeys == nil {
		l.evidenceKeys = map[string]*evidenceKeyLock{}
	}
	locks := make([]*evidenceKeyLock, len(keys))
	for i, key := range keys {
		lock := l.evidenceKeys[key]
		if lock == nil {
			lock = &evidenceKeyLock{}
			l.evidenceKeys[key] = lock
		}
		lock.references++
		locks[i] = lock
	}
	l.operationMu.Unlock()
	for i, key := range keys {
		if writes[key] {
			locks[i].mu.Lock()
		} else {
			locks[i].mu.RLock()
		}
	}
	return func() {
		for i := len(keys) - 1; i >= 0; i-- {
			if writes[keys[i]] {
				if locks[i].version.Load() == ^uint64(0) {
					locks[i].exhausted.Store(true)
				} else {
					locks[i].version.Add(1)
				}
				locks[i].mu.Unlock()
			} else {
				locks[i].mu.RUnlock()
			}
		}
		l.operationMu.Lock()
		for i, key := range keys {
			locks[i].references--
			if locks[i].references == 0 {
				delete(l.evidenceKeys, key)
			}
		}
		l.operationMu.Unlock()
	}
}
