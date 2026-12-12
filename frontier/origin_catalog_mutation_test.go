package frontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func newCatalogFixture(t *testing.T, compact bool) *originCatalogModel {
	t.Helper()
	db, e := badger.Open(frontierOptions(filepath.Join(t.TempDir(), "catalog"), 64))
	require.NoError(t, e)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return &originCatalogModel{db: db, compactOnly: compact}
}
func catalogCandidate(id int64, uri string, depth int) Candidate {
	return Candidate{Sequence: id, State: "pending", Request: message.FetcherRequest{URI: uri, Depth: depth}}
}
func putCatalog(t *testing.T, m *originCatalogModel, c Candidate) {
	t.Helper()
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.put(tx, c, 100) }))
}
func readCatalog(t *testing.T, m *originCatalogModel, class byte, now int64) []Candidate {
	t.Helper()
	rows, _, e := m.candidates(context.Background(), "host_diverse", class, now, 24, 4096, nil)
	require.NoError(t, e)
	return rows
}

func TestOriginCatalogHeadAdvanceClassesCooldownAndRecovery(t *testing.T) {
	for _, compact := range []bool{true, false} {
		t.Run(map[bool]string{true: "compact", false: "origin"}[compact], func(t *testing.T) {
			m := newCatalogFixture(t, compact)
			older := catalogCandidate(1, "http://one.alpha.test/older", 4)
			best := catalogCandidate(2, "http://one.alpha.test/best", 1)
			putCatalog(t, m, older)
			putCatalog(t, m, best)
			require.Equal(t, []int64{2}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
			best.State = "reserved"
			putCatalog(t, m, best)
			require.Equal(t, []int64{1}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
			older.Repeated = true
			putCatalog(t, m, older)
			require.Empty(t, readCatalog(t, m, 0, 100))
			require.Equal(t, []int64{1}, catalogSortedIDs(readCatalog(t, m, 1, 100)))
			require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.cool(tx, older.Request.URI, 200, 100) }))
			require.Empty(t, readCatalog(t, m, 1, 100))
			require.NoError(t, m.db.Update(func(tx *badger.Txn) error { n, e := m.releaseDue(tx, 199, 128); require.Zero(t, n); return e }))
			require.NoError(t, m.db.Update(func(tx *badger.Txn) error { n, e := m.releaseDue(tx, 200, 128); require.Equal(t, 1, n); return e }))
			require.Equal(t, []int64{1}, catalogSortedIDs(readCatalog(t, m, 1, 200)))
			older.State = "completed"
			older.Terminal = 201
			putCatalog(t, m, older)
			require.Empty(t, readCatalog(t, m, 1, 300))
			// Terminal records retain their identity outside the ready directory.
			var saved Candidate
			require.NoError(t, m.db.View(func(tx *badger.Txn) error { return catalogRead(tx, catalogID("mc/url/", 1), &saved) }))
			require.Equal(t, older, saved)
		})
	}
}

func TestOriginCatalogDelayedDirectoryContainsPendingWorkOnly(t *testing.T) {
	m := newCatalogFixture(t, false)
	a := catalogCandidate(1, "http://paced.test/first", 0)
	putCatalog(t, m, a)
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.cool(tx, a.Request.URI, 200, 100) }))
	a.State = "reserved"
	putCatalog(t, m, a)
	delayed := func() int {
		n := 0
		require.NoError(t, m.db.View(func(tx *badger.Txn) error {
			it := tx.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()
			for it.Seek([]byte("mc/delay/")); it.ValidForPrefix([]byte("mc/delay/")); it.Next() {
				n++
			}
			return nil
		}))
		return n
	}
	require.Zero(t, delayed(), "an origin with no pending work must not create wakeup debt")
	b := catalogCandidate(2, "http://paced.test/second", 0)
	putCatalog(t, m, b)
	require.Equal(t, 1, delayed())
	require.Empty(t, readCatalog(t, m, 0, 150))
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { n, err := m.releaseDue(tx, 200, 128); require.Equal(t, 1, n); return err }))
	require.Equal(t, []Candidate{b}, readCatalog(t, m, 0, 200))
	version := m.db.MaxVersion()
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.cool(tx, b.Request.URI, 0, 200) }))
	require.Equal(t, version, m.db.MaxVersion(), "an unchanged cooldown must not rewrite heads")
	b.State, b.Terminal = "completed", 201
	putCatalog(t, m, b)
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.cool(tx, b.Request.URI, 300, 200) }))
	require.Zero(t, delayed())
}

func TestOriginCatalogReopenPreservesDirectoryAndDelayState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog")
	db, e := badger.Open(frontierOptions(path, 64))
	require.NoError(t, e)
	defer func() { require.NoError(t, db.Close()) }()
	m := &originCatalogModel{db: db}
	c := catalogCandidate(77, "http://restart.test/", 0)
	putCatalog(t, m, c)
	require.NoError(t, db.Update(func(tx *badger.Txn) error { return m.cool(tx, c.Request.URI, 200, 100) }))
	require.NoError(t, db.Close())
	db, e = badger.Open(frontierOptions(path, 64))
	require.NoError(t, e)
	m = &originCatalogModel{db: db}
	require.Empty(t, readCatalog(t, m, 0, 100))
	require.NoError(t, db.Update(func(tx *badger.Txn) error { n, e := m.releaseDue(tx, 200, 128); require.Equal(t, 1, n); return e }))
	require.Equal(t, []Candidate{c}, readCatalog(t, m, 0, 200))
}

func TestOriginCatalogExactCollisionVerificationAndAtomicRollback(t *testing.T) {
	m := newCatalogFixture(t, false)
	m.hash = func([]byte) [32]byte { return [32]byte{7} }
	a, b := catalogCandidate(1, "http://a.test/", 0), catalogCandidate(2, "http://b.test/", 0)
	putCatalog(t, m, a)
	putCatalog(t, m, b)
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		id, e := m.exactID(tx, a.Request.URI)
		require.NoError(t, e)
		require.EqualValues(t, 1, id)
		id, e = m.exactID(tx, b.Request.URI)
		require.NoError(t, e)
		require.EqualValues(t, 2, id)
		return nil
	}))
	require.Error(t, m.db.Update(func(tx *badger.Txn) error { return m.put(tx, catalogCandidate(3, a.Request.URI, 0), 100) }))
	fault := errors.New("synthetic commit boundary failure")
	c := catalogCandidate(3, "http://c.test/", 0)
	require.ErrorIs(t, m.db.Update(func(tx *badger.Txn) error {
		if e := m.put(tx, c, 100); e != nil {
			return e
		}
		return fault
	}), fault)
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		_, e := m.exactID(tx, c.Request.URI)
		require.ErrorIs(t, e, badger.ErrKeyNotFound)
		return nil
	}))
	require.Equal(t, []int64{1, 2}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
}

func TestOriginCatalogBusyOriginDoesNotHideCanonicalSibling(t *testing.T) {
	m := newCatalogFixture(t, false)
	putCatalog(t, m, catalogCandidate(1, "http://busy.alpha.test/", 0))
	putCatalog(t, m, catalogCandidate(2, "http://ready.alpha.test/", 1))
	putCatalog(t, m, catalogCandidate(3, "http://ready.beta.test/", 0))
	rows, inspected, e := m.candidates(context.Background(), "host_diverse", 0, 100, 24, 4096, func(origin string) bool { return origin != "http://busy.alpha.test" })
	require.NoError(t, e)
	require.Equal(t, []int64{2, 3}, catalogSortedIDs(rows))
	require.Equal(t, 3, inspected)
}

func TestOriginCatalogPreservesTraversalWithinAvailableOriginCredits(t *testing.T) {
	for _, compact := range []bool{true, false} {
		m := newCatalogFixture(t, compact)
		for _, c := range []Candidate{catalogCandidate(1, "http://a.test/deep", 3), catalogCandidate(2, "http://a.test/shallow", 0), catalogCandidate(3, "http://b.test/middle", 2), catalogCandidate(4, "http://a.test/deep-new", 3)} {
			putCatalog(t, m, c)
		}
		for strategy, want := range map[string][]int64{"breadth_first": {2, 3, 1}, "depth_first": {4, 1, 3}} {
			rows, _, e := m.window(context.Background(), strategy, 0, 100, 10, 4096, func(string) int { return 2 })
			require.NoError(t, e)
			ids := []int64{}
			for _, c := range rows {
				ids = append(ids, c.Sequence)
			}
			require.Equal(t, want, ids)
		}
	}
}

func TestOriginCatalogBlockedHeadDoesNotHideAllowedURL(t *testing.T) {
	for _, compact := range []bool{true, false} {
		m := newCatalogFixture(t, compact)
		putCatalog(t, m, catalogCandidate(1, "http://a.test/blocked", 0))
		putCatalog(t, m, catalogCandidate(2, "http://a.test/allowed", 1))
		putCatalog(t, m, catalogCandidate(3, "http://b.test/", 0))
		p, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
		require.NoError(t, e)
		defer p.Close()
		m.policy = p
		require.NoError(t, p.Update(p.Configuration().Revision, []protection.List{{ID: "fixture", Name: "Fixture", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "http://a.test/blocked"}}}}, nil))
		require.Equal(t, []int64{2, 3}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
	}
}

func TestOriginCatalogConcurrentAbsentURLCannotAcquireTwoIDs(t *testing.T) {
	m := newCatalogFixture(t, true)
	prime := catalogCandidate(77, "http://same.test/prime", 0)
	prime.State = "completed"
	prime.Terminal = 1
	putCatalog(t, m, prime)
	a, b := m.db.NewTransaction(true), m.db.NewTransaction(true)
	defer a.Discard()
	defer b.Discard()
	uri := "http://same.test/"
	require.NoError(t, m.put(a, catalogCandidate(1, uri, 0), 100))
	require.NoError(t, m.put(b, catalogCandidate(2, uri, 0), 100))
	require.NoError(t, a.Commit())
	require.ErrorIs(t, b.Commit(), badger.ErrConflict)
	require.Error(t, m.db.Update(func(tx *badger.Txn) error { return m.put(tx, catalogCandidate(2, uri, 0), 100) }))
	require.Equal(t, []int64{1}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
}

func TestOriginCatalogStagingIdentityDoesNotChangeTraversalSequence(t *testing.T) {
	m := newCatalogFixture(t, false)
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error {
		first, e := m.intern(tx, "http://a.test/")
		require.NoError(t, e)
		second, e := m.intern(tx, "http://b.test/")
		require.NoError(t, e)
		require.Less(t, first, second)
		return nil
	}))
	putCatalog(t, m, catalogCandidate(1, "http://b.test/", 0))
	putCatalog(t, m, catalogCandidate(2, "http://a.test/", 0))
	rows, _, e := m.candidates(context.Background(), "breadth_first", 0, 100, 24, 4096, nil)
	require.NoError(t, e)
	require.Equal(t, "http://b.test/", rows[0].Request.URI)
	require.Equal(t, "http://a.test/", rows[1].Request.URI)
}

func TestOriginCatalogCanonicalGroupSeekRetainsReadySiblingsAndCacheCoverage(t *testing.T) {
	for _, cached := range []bool{false, true} {
		m := newCatalogFixture(t, false)
		if cached {
			m.workbench = &catalogWorkbench{}
		}
		for start := 0; start < 1000; start += 128 {
			require.NoError(t, m.db.Update(func(tx *badger.Txn) error {
				for n := start; n < min(start+128, 1000); n++ {
					if e := m.put(tx, catalogCandidate(int64(n+1), fmt.Sprintf("http://sub-%04d.alpha.test/", n), 0), 100); e != nil {
						return e
					}
				}
				return nil
			}))
		}
		putCatalog(t, m, catalogCandidate(1001, "http://beta.test/", 0))
		rows, inspected, e := m.candidates(context.Background(), "host_diverse", 0, 100, 24, 4096, nil)
		require.NoError(t, e)
		require.Len(t, rows, 2)
		require.Less(t, inspected, 10)
		// Changing capacity without a database write must still reach a
		// sibling omitted by the previous query's canonical-site seek.
		rows, _, e = m.candidates(context.Background(), "host_diverse", 0, 100, 24, 4096, func(origin string) bool {
			return origin == "http://sub-0999.alpha.test" || origin == "http://beta.test"
		})
		require.NoError(t, e)
		require.Equal(t, []int64{1000, 1001}, catalogSortedIDs(rows))
	}
}

func TestOriginCatalogBatchHeadCoalescingAndFailureAreAtomic(t *testing.T) {
	m := newCatalogFixture(t, false)
	a, b := catalogCandidate(1, "http://a.test/older", 5), catalogCandidate(2, "http://a.test/best", 1)
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.putBatch(tx, []Candidate{a, b}, 100) }))
	require.Equal(t, []int64{2}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
	a.Repeated = true
	b.State = "completed"
	b.Terminal = 200
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.putBatch(tx, []Candidate{a, b}, 100) }))
	require.Empty(t, readCatalog(t, m, 0, 100))
	require.Equal(t, []int64{1}, catalogSortedIDs(readCatalog(t, m, 1, 100)))
	bad := catalogCandidate(0, "http://invalid.test/", 0)
	require.Error(t, m.db.Update(func(tx *badger.Txn) error {
		return m.putBatch(tx, []Candidate{catalogCandidate(3, "http://new.test/", 0), bad}, 100)
	}))
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		_, e := m.exactID(tx, "http://new.test/")
		require.ErrorIs(t, e, badger.ErrKeyNotFound)
		return nil
	}))
}

func TestOriginCatalogIDExhaustionDoesNotWrap(t *testing.T) {
	m := newCatalogFixture(t, false)
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return catalogWrite(tx, []byte("mc/url-sequence"), ^uint64(0)) }))
	require.Error(t, m.db.Update(func(tx *badger.Txn) error { return m.put(tx, catalogCandidate(1, "http://a.test/", 0), 100) }))
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		_, e := m.exactID(tx, "http://a.test/")
		require.ErrorIs(t, e, badger.ErrKeyNotFound)
		return nil
	}))
}
